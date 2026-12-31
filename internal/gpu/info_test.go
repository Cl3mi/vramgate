package gpu

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestParseInfo(t *testing.T) {
	got, err := parseInfo("NVIDIA GeForce GTX 1660 SUPER, 7.5, 6144, 620.85.02\n")
	want := Info{Name: "NVIDIA GeForce GTX 1660 SUPER", ComputeCap: "7.5", MemoryMiB: 6144, Driver: "620.85.02"}
	if err != nil || got != want {
		t.Fatalf("parseInfo = %+v, %v; want %+v", got, err, want)
	}
	got, err = parseInfo("Old GPU, [N/A], 4096, 470.1\n")
	if err != nil || got.ComputeCap != "" || got.MemoryMiB != 4096 {
		t.Fatalf("[N/A] compute: %+v, %v; want ComputeCap empty, no error", got, err)
	}
	for _, out := range []string{"", "a, b\n", "x, 7.5, lots, 1\n"} {
		if i, err := parseInfo(out); err == nil {
			t.Errorf("parseInfo(%q) = %+v, want an error", out, i)
		}
	}
}

func TestInfo(t *testing.T) {
	path, argsFile := fakeSMI(t, "NVIDIA RTX PRO 6000 Blackwell, 12.0, 97887, 580.1\\n")
	var d Describer = NvidiaSMI{Path: path, Index: 1}
	i, err := d.Info(context.Background())
	if err != nil || i.ComputeCap != "12.0" || i.MemoryMiB != 97887 {
		t.Fatalf("Info = %+v, %v", i, err)
	}
	args, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(args), "-i 1 --format=csv,noheader,nounits --query-gpu=name,compute_cap,memory.total,driver_version") {
		t.Fatalf("args = %q", args)
	}
}

func TestFakeInfo(t *testing.T) {
	f := NewFake(6144)
	if _, err := f.Info(context.Background()); err == nil {
		t.Fatal("Info without SetInfo: want an error")
	}
	f.SetInfo(Info{ComputeCap: "7.5"})
	if i, err := f.Info(context.Background()); err != nil || i.ComputeCap != "7.5" {
		t.Fatalf("Info = %+v, %v", i, err)
	}
}
