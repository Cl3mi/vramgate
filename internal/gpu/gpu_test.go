package gpu

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestParseTotal(t *testing.T) {
	if v, err := parseTotal("6144\n"); err != nil || v != 6144 {
		t.Fatalf("parseTotal = %d, %v", v, err)
	}
	for _, bad := range []string{"", "N/A", "0"} {
		if _, err := parseTotal(bad); err == nil {
			t.Errorf("parseTotal(%q): no error", bad)
		}
	}
}

func TestParseApps(t *testing.T) {
	got, err := parseApps("3902, 10\n2036938, 902\n\n2036938, 2\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[int]int{3902: 10, 2036938: 904}; !reflect.DeepEqual(got, want) {
		t.Fatalf("parseApps = %v, want %v", got, want)
	}
	if got, err := parseApps(""); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v, %v", got, err)
	}
	if _, err := parseApps("12, [N/A]\n"); err == nil {
		t.Fatal("no error for N/A memory")
	}
}

// fakeSMI writes a script that answers like nvidia-smi and records its args.
func fakeSMI(t *testing.T, output string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := "#!/bin/sh\necho \"$@\" > " + argsFile + "\nprintf '" + output + "'\n"
	path := filepath.Join(dir, "nvidia-smi")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // G306: test script must be executable
		t.Fatal(err)
	}
	return path, argsFile
}

// fakeProc builds /proc children files: 10 -> 11, 12; 11 -> 13.
func fakeProc(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for pid, children := range map[string]string{"10": "11 12 ", "11": "13", "12": "", "13": ""} {
		dir := filepath.Join(root, pid, "task", pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "children"), []byte(children), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestProcessTree(t *testing.T) {
	got := processTree(fakeProc(t), 10)
	slices.Sort(got)
	if want := []int{10, 11, 12, 13}; !slices.Equal(got, want) {
		t.Fatalf("processTree = %v, want %v", got, want)
	}
	if got := processTree(t.TempDir(), 42); !slices.Equal(got, []int{42}) {
		t.Fatalf("missing process: %v", got)
	}
}

func TestProcessMiBCountsDescendants(t *testing.T) {
	// 10 is docker-init, 11 the runtime, 13 a helper; 99 is unrelated.
	path, _ := fakeSMI(t, "11, 900\\n13, 50\\n99, 7\\n")
	n := NvidiaSMI{Path: path, ProcRoot: fakeProc(t)}
	if mib, err := n.ProcessMiB(context.Background(), 10); err != nil || mib != 950 {
		t.Fatalf("ProcessMiB = %d, %v; want 950", mib, err)
	}
}

func TestNvidiaSMIQueries(t *testing.T) {
	path, argsFile := fakeSMI(t, "7, 512\\n9, 100\\n")
	n := NvidiaSMI{Path: path, Index: 1, ProcRoot: t.TempDir()}
	mib, err := n.ProcessMiB(context.Background(), 7)
	if err != nil || mib != 512 {
		t.Fatalf("ProcessMiB = %d, %v", mib, err)
	}
	args, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(args), "-i 1 --format=csv,noheader,nounits --query-compute-apps=pid,used_memory") {
		t.Fatalf("args = %q", args)
	}
	if mib, _ := n.ProcessMiB(context.Background(), 8); mib != 0 {
		t.Fatalf("unknown pid = %d, want 0", mib)
	}
}

func TestNvidiaSMIReportsFailure(t *testing.T) {
	n := NvidiaSMI{Path: filepath.Join(t.TempDir(), "missing")}
	if _, err := n.TotalMiB(context.Background()); err == nil || !strings.Contains(err.Error(), "nvidia-smi") {
		t.Fatalf("err = %v", err)
	}
}

func TestFake(t *testing.T) {
	f := NewFake(6144)
	f.SetProcess(5, 700)
	if total, _ := f.TotalMiB(context.Background()); total != 6144 {
		t.Fatalf("total = %d", total)
	}
	if mib, _ := f.ProcessMiB(context.Background(), 5); mib != 700 {
		t.Fatalf("pid 5 = %d", mib)
	}
	f.SetProcess(5, 0)
	if mib, _ := f.ProcessMiB(context.Background(), 5); mib != 0 {
		t.Fatalf("pid 5 after removal = %d", mib)
	}
}
