package bench

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Cl3mi/vramgate/internal/gpu"
)

func TestLocalHost(t *testing.T) {
	g := gpu.NewFake(6144)
	g.SetInfo(gpu.Info{Name: "NVIDIA GeForce GTX 1660 SUPER", ComputeCap: "7.5", MemoryMiB: 6144, Driver: "620.85.02"})
	h := LocalHost(context.Background(), g)
	if !h.Local || h.GPU != "NVIDIA GeForce GTX 1660 SUPER" || h.Compute != "7.5" || h.MemoryMiB != 6144 || h.Driver != "620.85.02" {
		t.Errorf("LocalHost = %+v", h)
	}
	if h := LocalHost(context.Background(), nil); !h.Local || h.GPU != "" {
		t.Errorf("without a GPU reader: %+v", h)
	}

	path := filepath.Join(t.TempDir(), "cpuinfo")
	if err := os.WriteFile(path, []byte("processor\t: 0\nvendor_id\t: GenuineIntel\nmodel name\t: Intel(R) Core(TM) i5-9400F CPU @ 2.90GHz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := cpuModel(path); got != "Intel(R) Core(TM) i5-9400F CPU @ 2.90GHz" {
		t.Errorf("cpuModel = %q", got)
	}
	if got := cpuModel(filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Errorf("cpuModel of a missing file = %q, want empty", got)
	}
}
