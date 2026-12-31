// Package doctor checks whether a host is ready to run vramgate (design
// §9): the NVIDIA driver, CUDA and the container toolkit's CDI spec,
// Docker, free disk in the model store, the clock, the CA and the
// published certificates, the catalog and its runtime images, and a
// running gateway's health. Each check reads the host only through Env, so
// tests run them without a GPU or Docker.
package doctor

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/Cl3mi/vramgate/internal/backend/docker"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/health"
)

// Status is the verdict of one check.
type Status string

const (
	OK   Status = "ok"
	Warn Status = "warn"
	Fail Status = "fail"
	// Skip is a check that does not apply (offline, no CA, no gateway
	// running); it does not change the exit code.
	Skip Status = "skip"
)

// Result is the outcome of one check. Fix says what to do when it is not
// ok.
type Result struct {
	Check   string
	Status  Status
	Message string
	Fix     string
}

// Check is one named check.
type Check struct {
	Name string
	Run  func(ctx context.Context, env *Env) Result
}

// Docker is the part of the Docker Engine API the checks use.
type Docker interface {
	Version(ctx context.Context) (docker.Version, error)
	HasImage(ctx context.Context, ref string) (bool, error)
}

// Env is everything the checks read from the host.
type Env struct {
	CatalogPath string
	StoreDir    string
	PKIDir      string
	CertsDir    string
	AdminSocket string
	DockerHost  string
	// Online allows the clock check to ask TimeURL for the time.
	Online  bool
	TimeURL string

	Now func() time.Time
	// Command runs a program and returns its standard output (nvidia-smi).
	Command func(ctx context.Context, name string, args ...string) (string, error)
	// CDIDirs are searched for the NVIDIA container toolkit's CDI spec.
	CDIDirs []string
	// FreeBytes is the space an unprivileged user may still write on the
	// filesystem of path.
	FreeBytes func(path string) (uint64, error)
	// Docker is nil when --docker-host cannot be used; DockerErr says why.
	Docker    Docker
	DockerErr error
	// HTTPDate returns the time of an answer from url (its Date, plus its
	// Age when it comes from a cache).
	HTTPDate func(ctx context.Context, url string) (time.Time, error)
	// Health asks the running gateway, through its admin socket.
	Health func(ctx context.Context) (health.Report, error)
	// ValidateCatalog dry-runs a parsed catalog through the runtime
	// adapters, as serve does at startup, for a GPU of totalMiB (0:
	// unknown).
	ValidateCatalog func(ctx context.Context, cat *catalog.Catalog, totalMiB int) error
	// GPU describes the host's GPU; nil when there is none to read.
	GPU func(ctx context.Context) (gpu.Info, error)
	// StatePath is serve's state file (pinned and disabled models, learned
	// VRAM), and VRAMMarginMiB serve's --vram-margin-mib.
	StatePath     string
	VRAMMarginMiB int
}

// checkTimeout bounds each check.
const checkTimeout = 15 * time.Second

// Checks are all checks, in the order doctor runs them.
var Checks = []Check{
	{"nvidia-driver", checkDriver},
	{"cuda", checkCUDA},
	{"container-toolkit", checkCDI},
	{"docker", checkDocker},
	{"disk", checkDisk},
	{"clock", checkClock},
	{"ca", checkCA},
	{"certificates", checkLeaves},
	{"catalog", checkCatalog},
	{"images", checkImages},
	{"gateway", checkGateway},
}

// Run runs checks in order, each bounded by its own timeout.
func Run(ctx context.Context, env *Env, checks []Check) []Result {
	out := make([]Result, 0, len(checks))
	for _, c := range checks {
		cctx, cancel := context.WithTimeout(ctx, checkTimeout)
		r := c.Run(cctx, env)
		cancel()
		r.Check = c.Name
		if r.Status == OK {
			r.Fix = ""
		}
		out = append(out, r)
	}
	return out
}

// ExitCode is doctor's exit status: 2 if a check failed, else 1 if one
// warned, else 0.
func ExitCode(rs []Result) int {
	code := 0
	for _, r := range rs {
		switch r.Status {
		case Fail:
			return 2
		case Warn:
			code = 1
		}
	}
	return code
}

// Print writes one line per result, a fix line under each that is not ok,
// and a summary.
func Print(w io.Writer, rs []Result) {
	counts := map[Status]int{}
	for _, r := range rs {
		counts[r.Status]++
		fmt.Fprintf(w, "%-4s  %-17s  %s\n", r.Status, r.Check, r.Message)
		if r.Fix != "" {
			fmt.Fprintf(w, "%-4s  %-17s  fix: %s\n", "", "", r.Fix)
		}
	}
	fmt.Fprintf(w, "\n%d ok, %s, %s, %d skipped\n", counts[OK], plural(counts[Warn], "warning"), plural(counts[Fail], "failure"), counts[Skip])
}

// worst folds the results of several findings of one check into one: the
// worst status wins, messages and fixes are joined.
type worst struct{ Result }

func (w *worst) add(s Status, msg, fix string) {
	rank := map[Status]int{OK: 0, Skip: 0, Warn: 1, Fail: 2}
	if w.Status == "" || rank[s] > rank[w.Status] {
		w.Status = s
	}
	w.Message = join(w.Message, msg)
	w.Fix = join(w.Fix, fix)
}

func join(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "" || a == b:
		return a
	}
	return a + "; " + b
}
