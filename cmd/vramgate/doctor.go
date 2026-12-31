package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/backend/docker"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/doctor"
	"github.com/Cl3mi/vramgate/internal/gpu"
)

// doctorChecks are the checks doctor runs; tests replace them.
var doctorChecks = doctor.Checks

// cmdDoctor checks whether this host can run vramgate and exits 0 (all
// ok), 1 (a warning) or 2 (a failure; also a usage error, as for every
// command).
func cmdDoctor(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.Usage = func() { doctorUsage(fs) }
	var sf storeFlags
	sf.register(fs)
	var af adminFlags
	af.register(fs)
	dockerHost := fs.String("docker-host", envOr("DOCKER_HOST", "unix:///var/run/docker.sock"), "Docker Engine API (unix:// or tcp://)")
	pkiDir := fs.String("pki-dir", "/var/lib/vramgate/pki", "CA directory (serve's --pki-dir)")
	certsDir := fs.String("mtls-certs-dir", "/var/lib/vramgate/certs", "published leaves (serve's --mtls-certs-dir)")
	online := fs.Bool("online", false, "compare the clock with --time-url (doctor is offline otherwise)")
	timeURL := fs.String("time-url", "https://huggingface.co", "HTTPS URL whose Date header --online compares the clock with")
	statePath := fs.String("state", "/var/lib/vramgate/state.json", "serve's state file: pinned and disabled models and learned VRAM, for the catalog's fit")
	margin := fs.Int("vram-margin-mib", 512, "serve's --vram-margin-mib, for the catalog's fit")
	gpuIndex := fs.Int("gpu-index", 0, "GPU the catalog is checked against (serve's --gpu-index)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	// The store as given, like the other paths: doctor mounts nothing, so it
	// needs no absolute path (storeDir), and its findings name the store as
	// the operator did.
	env := &doctor.Env{
		CatalogPath: sf.catalog, StoreDir: filepath.Clean(sf.store), PKIDir: *pkiDir, CertsDir: *certsDir, AdminSocket: af.socket,
		DockerHost: *dockerHost, Online: *online, TimeURL: *timeURL,
		Now:             time.Now,
		Command:         runCommand,
		CDIDirs:         []string{"/etc/cdi", "/var/run/cdi"},
		FreeBytes:       freeBytes,
		HTTPDate:        httpDate,
		Health:          admin.NewClient(af.socket).Health,
		ValidateCatalog: dryRunCatalog,
		GPU:             describeGPU(*gpuIndex),
		StatePath:       *statePath,
		VRAMMarginMiB:   *margin,
	}
	// A nil *docker.Client must not become a non-nil interface.
	if dc, err := docker.NewClient(*dockerHost); err != nil {
		env.DockerErr = err
	} else {
		env.Docker = dc
	}
	results := doctor.Run(ctx, env, doctorChecks)
	doctor.Print(out, results)
	if code := doctor.ExitCode(results); code != 0 {
		return &exitError{code: code}
	}
	return nil
}

// doctorUsage is doctor's -h: what it does, its exit status and its flags.
func doctorUsage(fs *flag.FlagSet) {
	fmt.Fprint(fs.Output(), `Usage: vramgate doctor [flags]

Checks whether this host can run vramgate, with a fix for every finding.
Exit status: 0 when every check is ok or skipped, 1 when one warns, 2 when
one fails or the flags are wrong.

Flags:
`)
	fs.PrintDefaults()
}

// runCommand runs a program and returns its standard output; a failure
// carries the start of its standard error.
func runCommand(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: the checks run nvidia-smi with arguments of their own
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		stderr := strings.TrimSpace(string(ee.Stderr))
		if len(stderr) > 300 {
			stderr = stderr[:300]
		}
		return string(out), fmt.Errorf("%w: %s", err, stderr)
	}
	return string(out), err
}

// httpDate returns the time of an answer to a HEAD request to url
// (through HTTPS_PROXY, if set): its Date plus its Age. A CDN cache
// (huggingface.co's) answers with the Date of the cached original, and Age
// says how old that is.
func httpDate(ctx context.Context, url string) (time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return time.Time{}, err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return time.Time{}, err
	}
	_ = resp.Body.Close()
	date := resp.Header.Get("Date")
	if date == "" {
		return time.Time{}, fmt.Errorf("%s sent no Date header", url)
	}
	t, err := http.ParseTime(date)
	if err != nil {
		return time.Time{}, err
	}
	if age, err := strconv.Atoi(resp.Header.Get("Age")); err == nil && age > 0 {
		t = t.Add(time.Duration(age) * time.Second)
	}
	return t, nil
}

// describeGPU reads the GPU index through newGPU.
func describeGPU(index int) func(context.Context) (gpu.Info, error) {
	return func(ctx context.Context) (gpu.Info, error) {
		d, ok := newGPU(index).(gpu.Describer)
		if !ok {
			return gpu.Info{}, errors.New("the GPU reader cannot describe the GPU")
		}
		return d.Info(ctx)
	}
}

// dryRunCatalog runs the catalog through the runtime adapters as serve
// does, for a GPU of totalMiB, or (0) with the GPU total if nvidia-smi
// reads one.
func dryRunCatalog(ctx context.Context, cat *catalog.Catalog, totalMiB int) error {
	p := adapter.Params{}
	if totalMiB > 0 {
		p = adapter.Params{TotalMiB: totalMiB, TotalMeasured: true}
	} else if total, err := (gpu.NvidiaSMI{}).TotalMiB(ctx); err == nil {
		p = adapter.Params{TotalMiB: total, TotalMeasured: true}
	}
	return validateCatalog(cat, runtimeAdapters(), p)
}
