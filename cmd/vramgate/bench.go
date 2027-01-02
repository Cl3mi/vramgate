package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/bench"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/scheduler"
)

// isTerminal reports whether r is an interactive terminal; tests replace it.
var isTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// cmdBench runs a bench subcommand (report), or the bench itself. Progress
// and the confirmation go to errOut, the Markdown report to out.
func cmdBench(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) error {
	if len(args) > 0 && args[0] == "report" {
		return cmdBenchReport(args[1:], out)
	}
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	fs.SetOutput(errOut)
	base := fs.String("url", "http://127.0.0.1:8090", "the gateway's OpenAI-compatible base URL: serve's listener, or the edge (https)")
	keyFile := fs.String("key-file", "", "file with the API key (default: $VRAMGATE_BENCH_KEY; none for serve's plain listener)")
	caFile := fs.String("ca-file", "", "CA certificate (PEM) to trust for an https --url")
	var af adminFlags
	af.register(fs)
	catPath := fs.String("catalog", "catalog/dev.yaml", "the catalog the gateway serves")
	models := fs.String("models", "", "comma-separated model ids or aliases (default: every alias target)")
	runs := fs.Int("runs", 10, "requests per measurement, after one uncounted warm-up")
	coldRuns := fs.Int("cold-runs", 3, "cold loads per model, and swap rounds per alias (--disruptive)")
	disruptive := fs.Bool("disruptive", false, "also measure cold loads, sleep and wake, and alias swaps; restores modes and aliases afterwards")
	yes := fs.Bool("yes", false, "do not ask before a --disruptive run")
	overhead := fs.String("overhead", "", "output of `go test -run '^$' -bench GatewayOverhead ./test/integration` to include (in-process)")
	outDir := fs.String("out", "", "write bench-<UTC time>.json and .md here instead of the Markdown to stdout")
	gpuIndex := fs.Int("gpu-index", 0, "GPU to describe in the report when the gateway runs on this host")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if *runs < 1 || *coldRuns < 1 {
		return fmt.Errorf("%w: --runs and --cold-runs must be at least 1", errUsage)
	}
	if *disruptive && !*yes && !isTerminal(in) {
		return fmt.Errorf("%w: --disruptive unloads and swaps models; it needs --yes when stdin is not a terminal", errUsage)
	}
	u, err := url.Parse(*base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%w: --url %q is not an http(s) URL", errUsage, *base)
	}
	key, err := benchKey(*keyFile, os.Getenv)
	if err != nil {
		return err
	}
	cat, err := catalog.Load(*catPath)
	if err != nil {
		return err
	}
	names := modelList(*models)
	if *disruptive && !*yes {
		ok, err := confirm(in, errOut, cat, names, *coldRuns)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: not confirmed; nothing was measured", errUsage)
		}
	}
	client, err := benchHTTP(*caFile)
	if err != nil {
		return err
	}
	var extra []bench.Result
	if *overhead != "" {
		f, err := os.Open(*overhead)
		if err != nil {
			return err
		}
		extra, err = bench.ParseOverhead(f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", *overhead, err)
		}
	}
	host := bench.Host{}
	if loopback(u) {
		d, _ := newGPU(*gpuIndex).(gpu.Describer)
		host = bench.LocalHost(ctx, d)
	}
	rep, runErr := bench.Run(ctx, bench.Config{
		API:   bench.API{Base: *base, Key: key, HTTP: client},
		Admin: admin.NewClient(af.socket), Catalog: cat, CatalogFile: *catPath, Models: names,
		Runs: *runs, ColdRuns: *coldRuns, Disruptive: *disruptive,
		Command: strings.Join(append([]string{"vramgate", "bench"}, args...), " "),
		Host:    host, Gateway: bench.Gateway{URL: *base, Path: gatewayPath(*base), Version: "unknown"},
		Log: slog.New(slog.NewTextHandler(errOut, nil)),
	})
	if rep.Version == 0 {
		return runErr
	}
	rep.Results = append(rep.Results, extra...)
	if err := writeBenchReport(rep, *outDir, out, errOut); err != nil {
		return errors.Join(runErr, err)
	}
	switch {
	case runErr != nil:
		return runErr
	case len(rep.Skipped) > 0:
		return &exitError{code: 1, err: fmt.Errorf("%d measurements were skipped or failed (listed in the report)", len(rep.Skipped))}
	}
	return nil
}

// modelList splits --models at commas, dropping blanks; empty means every
// alias target.
func modelList(s string) []string {
	var out []string
	for _, n := range strings.Split(s, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// benchKey reads the API key from file, or else from $VRAMGATE_BENCH_KEY.
// No key is fine for serve's own listener.
func benchKey(file string, getenv func(string) string) (string, error) {
	if file == "" {
		return getenv("VRAMGATE_BENCH_KEY"), nil
	}
	data, err := os.ReadFile(file) //nolint:gosec // G304: the operator names the key file
	if err != nil {
		return "", fmt.Errorf("--key-file: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// benchHTTP returns the client for the API, trusting caFile if given.
func benchHTTP(caFile string) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	if caFile != "" {
		pem, err := os.ReadFile(caFile) //nolint:gosec // G304: the operator names the CA file
		if err != nil {
			return nil, fmt.Errorf("--ca-file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("--ca-file %s: no PEM certificate", caFile)
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: tr}, nil
}

// gatewayPath is "edge" for an https URL (Caddy and LiteLLM in front of
// serve) and "direct" for serve's plain listener.
func gatewayPath(base string) string {
	if strings.HasPrefix(base, "https://") {
		return "edge"
	}
	return "direct"
}

// loopback reports whether u names this host, where the bench can then
// describe the gateway's GPU.
func loopback(u *url.URL) bool {
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// confirm names what a disruptive run changes and asks to go on.
func confirm(in io.Reader, out io.Writer, cat *catalog.Catalog, names []string, coldRuns int) (bool, error) {
	ids, err := bench.ResolveModels(cat, scheduler.Snapshot{Aliases: cat.Aliases}, names)
	if err != nil {
		return false, fmt.Errorf("%w: --models: %w", errUsage, err)
	}
	var sleeps, swaps []string
	for _, id := range ids {
		if m, _ := cat.Get(id); m.StandbyMiB > 0 {
			sleeps = append(sleeps, id)
		}
	}
	for alias, target := range cat.Aliases {
		m, _ := cat.Get(target)
		other := slices.ContainsFunc(cat.Models, func(o catalog.Model) bool { return o.ID != target && o.Modality == m.Modality })
		if slices.Contains(ids, target) && !cat.Locked(alias) && other {
			swaps = append(swaps, alias)
		}
	}
	slices.Sort(swaps)
	fmt.Fprintf(out, "vramgate bench --disruptive unloads and reloads %s (%d cold loads each)", strings.Join(ids, ", "), coldRuns)
	if len(sleeps) > 0 {
		fmt.Fprintf(out, ", puts %s to sleep", strings.Join(sleeps, ", "))
	}
	for _, a := range swaps {
		fmt.Fprintf(out, ", swaps alias %s to another model and back", a)
	}
	fmt.Fprint(out, ", and then restores every mode and alias. Requests to these models wait for their loads meanwhile.\nContinue? [y/N] ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}

// writeBenchReport writes the report to dir as JSON and Markdown, or the
// Markdown to out when dir is empty.
func writeBenchReport(rep bench.Report, dir string, out, errOut io.Writer) error {
	if dir == "" {
		_, err := io.WriteString(out, rep.Markdown())
		return err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	name := filepath.Join(dir, "bench-"+rep.Started.UTC().Format("20060102T150405Z"))
	if err := os.WriteFile(name+".json", append(data, '\n'), 0o644); err != nil { //nolint:gosec // G306: a report, not a secret
		return err
	}
	if err := os.WriteFile(name+".md", []byte(rep.Markdown()), 0o644); err != nil { //nolint:gosec // G306: a report, not a secret
		return err
	}
	fmt.Fprintf(errOut, "wrote %s.json and %s.md\n", name, name)
	return nil
}

func readBenchReport(path string) (bench.Report, error) {
	var r bench.Report
	data, err := os.ReadFile(path) //nolint:gosec // G304: the operator names the report
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	if r.Version != 1 {
		return r, fmt.Errorf("%s: report version %d, want 1", path, r.Version)
	}
	return r, nil
}

// cmdBenchReport prints a report's Markdown, or with --update regenerates
// the marked sections in each file.
func cmdBenchReport(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("bench report", flag.ContinueOnError)
	var files []string
	fs.Func("update", "regenerate the sections between <!-- bench:NAME:begin --> and <!-- bench:NAME:end --> in this file (repeatable)", func(s string) error {
		files = append(files, s)
		return nil
	})
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("%w: bench report [--update FILE]... REPORT.json", errUsage)
	}
	rep, err := readBenchReport(fs.Arg(0))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		_, err := io.WriteString(out, rep.Markdown())
		return err
	}
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // G304: the operator names the files
		if err != nil {
			return err
		}
		doc, err := updateSections(string(data), rep)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if err := os.WriteFile(f, []byte(doc), 0o644); err != nil { //nolint:gosec // G306: documentation
			return err
		}
	}
	return nil
}

// sectionRE matches one generated section, begin marker to end marker.
var sectionRE = regexp.MustCompile(`(?s)<!-- bench:([a-z]+):begin -->\n.*?<!-- bench:([a-z]+):end -->`)

// updateSections replaces every generated section of doc with the report's.
func updateSections(doc string, rep bench.Report) (string, error) {
	locs := sectionRE.FindAllStringSubmatchIndex(doc, -1)
	if len(locs) == 0 {
		return "", errors.New("no <!-- bench:NAME:begin --> marker")
	}
	var b strings.Builder
	last := 0
	for _, l := range locs {
		begin, end := doc[l[2]:l[3]], doc[l[4]:l[5]]
		if begin != end {
			return "", fmt.Errorf("section %s ends with the marker of %s", begin, end)
		}
		sec, err := rep.Section(begin)
		if err != nil {
			return "", err
		}
		b.WriteString(doc[last:l[0]])
		fmt.Fprintf(&b, "<!-- bench:%s:begin -->\n%s<!-- bench:%s:end -->", begin, sec, begin)
		last = l[1]
	}
	b.WriteString(doc[last:])
	return b.String(), nil
}
