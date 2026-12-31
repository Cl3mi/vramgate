package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

// commands answers Command with canned output per command line.
type commands map[string]struct {
	out string
	err error
}

func (c commands) run(_ context.Context, name string, args ...string) (string, error) {
	r, ok := c[strings.Join(append([]string{name}, args...), " ")]
	if !ok {
		return "", fmt.Errorf("exec: %q: %w", name, exec.ErrNotFound)
	}
	return r.out, r.err
}

const smiQuery = "nvidia-smi --query-gpu=driver_version,name,memory.total,compute_cap --format=csv,noheader,nounits"

func run(t *testing.T, check func(context.Context, *Env) Result, env *Env) Result {
	t.Helper()
	if env.Now == nil {
		env.Now = func() time.Time { return now }
	}
	return check(context.Background(), env)
}

func expect(t *testing.T, r Result, status Status, msg string) {
	t.Helper()
	if r.Status != status || !strings.Contains(r.Message, msg) {
		t.Errorf("got %s %q, want %s containing %q", r.Status, r.Message, status, msg)
	}
	if status != OK && status != Skip && r.Fix == "" {
		t.Errorf("%s without a fix: %q", status, r.Message)
	}
}

func TestCheckDriver(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cmds   commands
		status Status
		msg    string
	}{
		{"one GPU", commands{smiQuery: {out: "620.85.02, NVIDIA GeForce GTX 1660 SUPER, 6144, 7.5\n"}}, OK,
			"driver 620.85.02: NVIDIA GeForce GTX 1660 SUPER (6144 MiB, compute 7.5)"},
		{"two GPUs", commands{smiQuery: {out: "550.54, NVIDIA H100, 81559, 9.0\n550.54, NVIDIA H100, 81559, 9.0\n"}}, OK,
			"NVIDIA H100 (81559 MiB, compute 9.0), NVIDIA H100 (81559 MiB, compute 9.0)"},
		{"no compute", commands{smiQuery: {out: "470.1, Old GPU, 4096, [N/A]\n"}}, OK, "Old GPU (4096 MiB)"},
		{"no nvidia-smi", commands{}, Fail, "nvidia-smi not found"},
		{"driver not loaded", commands{smiQuery: {err: errors.New("exit status 9: NVIDIA-SMI has failed")}}, Fail, "NVIDIA-SMI has failed"},
		{"no GPU", commands{smiQuery: {out: "No devices were found\n"}}, Fail, "lists no GPU"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, run(t, checkDriver, &Env{Command: tc.cmds.run}), tc.status, tc.msg)
		})
	}
}

func TestCheckCUDA(t *testing.T) {
	header := func(v string) commands {
		return commands{"nvidia-smi": {out: "+---+\n| NVIDIA-SMI 620.85.02   " + v + " |\n"}}
	}
	for _, tc := range []struct {
		name   string
		cmds   commands
		status Status
		msg    string
	}{
		{"new header", header("KMD Version: 620.85.02     CUDA UMD Version: 13.5"), OK, "CUDA 13.5"},
		{"old header", header("Driver Version: 550.54.14      CUDA Version: 12.4"), OK, "CUDA 12.4"},
		{"too old", header("Driver Version: 470.82.01      CUDA Version: 11.4"), Fail, "CUDA 11.4"},
		{"not reported", header("Driver Version: 550.54.14"), Warn, "no CUDA version"},
		{"no nvidia-smi", commands{}, Fail, "nvidia-smi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, run(t, checkCUDA, &Env{Command: tc.cmds.run}), tc.status, tc.msg)
		})
	}
}

func TestCheckCDI(t *testing.T) {
	spec := func(t *testing.T, name, content string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	full := "cdiVersion: 0.5.0\nkind: nvidia.com/gpu\ndevices:\n  - name: \"0\"\n  - name: all\n"
	for _, tc := range []struct {
		name   string
		dirs   func(t *testing.T) []string
		status Status
		msg    string
	}{
		{"yaml spec", func(t *testing.T) []string { return []string{t.TempDir(), spec(t, "nvidia.yaml", full)} }, OK, "devices 0, all"},
		{"json spec", func(t *testing.T) []string {
			return []string{spec(t, "nvidia.json", `{"cdiVersion":"0.5.0","kind":"nvidia.com/gpu","devices":[{"name":"all"}]}`)}
		}, OK, "devices all"},
		{"no all device", func(t *testing.T) []string {
			return []string{spec(t, "nvidia.yaml", "kind: nvidia.com/gpu\ndevices:\n  - name: \"0\"\n")}
		}, Fail, "has no device all"},
		{"another vendor only", func(t *testing.T) []string {
			return []string{spec(t, "amd.yaml", "kind: amd.com/gpu\ndevices:\n  - name: all\n")}
		}, Fail, "no CDI spec"},
		{"missing directories", func(t *testing.T) []string { return []string{filepath.Join(t.TempDir(), "cdi")} }, Fail, "no CDI spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, run(t, checkCDI, &Env{CDIDirs: tc.dirs(t)}), tc.status, tc.msg)
		})
	}
}

func TestRunExitCodeAndPrint(t *testing.T) {
	checks := []Check{
		{"good", func(context.Context, *Env) Result { return Result{Status: OK, Message: "fine", Fix: "dropped"} }},
		{"skipped", func(context.Context, *Env) Result { return Result{Status: Skip, Message: "not here"} }},
		{"meh", func(context.Context, *Env) Result { return Result{Status: Warn, Message: "low", Fix: "do x"} }},
	}
	rs := Run(context.Background(), &Env{}, checks)
	if ExitCode(rs) != 1 {
		t.Errorf("exit %d with a warning, want 1", ExitCode(rs))
	}
	if ExitCode(rs[:2]) != 0 {
		t.Errorf("exit %d with ok and skip, want 0", ExitCode(rs[:2]))
	}
	failing := append(rs, Result{Check: "bad", Status: Fail, Message: "broken", Fix: "do y"})
	if ExitCode(failing) != 2 {
		t.Errorf("exit %d with a failure, want 2", ExitCode(failing))
	}
	if code := ExitCode([]Result{{Status: Fail}, {Status: Warn}, {Status: OK}}); code != 2 {
		t.Errorf("exit %d with a failure before a warning, want 2", code)
	}
	var b bytes.Buffer
	Print(&b, failing)
	want := `ok    good               fine
skip  skipped            not here
warn  meh                low
                         fix: do x
fail  bad                broken
                         fix: do y

1 ok, 1 warning, 1 failure, 1 skipped
`
	if b.String() != want {
		t.Errorf("printed:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestChecksHaveUniqueNames(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range Checks {
		if seen[c.Name] || c.Run == nil {
			t.Errorf("check %q twice or without a function", c.Name)
		}
		seen[c.Name] = true
	}
}
