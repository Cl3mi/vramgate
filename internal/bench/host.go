package bench

import (
	"bufio"
	"context"
	"os"
	"strings"

	"github.com/Cl3mi/vramgate/internal/gpu"
)

// LocalHost describes this machine: the GPU d reports (nil or an error
// leaves the GPU fields empty) and the CPU model in /proc/cpuinfo.
func LocalHost(ctx context.Context, d gpu.Describer) Host {
	h := Host{Local: true, CPU: cpuModel("/proc/cpuinfo")}
	if d != nil {
		if info, err := d.Info(ctx); err == nil {
			h.GPU, h.Compute, h.MemoryMiB, h.Driver = info.Name, info.ComputeCap, info.MemoryMiB, info.Driver
		}
	}
	return h
}

// cpuModel returns the first "model name" in a cpuinfo file, or "".
func cpuModel(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok && strings.TrimSpace(k) == "model name" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
