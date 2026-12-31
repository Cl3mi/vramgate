package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/doctor"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/state"
)

// cmdCatalog runs a catalog subcommand: check.
func cmdCatalog(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "check" {
		return fmt.Errorf("%w: catalog needs a subcommand: check", errUsage)
	}
	return cmdCatalogCheck(ctx, args[1:], out)
}

// cmdCatalogCheck checks a catalog offline against the GPU it declares, or
// with --host against this host's, and exits like doctor: 0 ok, 1 a
// warning, 2 a failure (or a usage error).
func cmdCatalogCheck(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("catalog check", flag.ContinueOnError)
	path := fs.String("catalog", "catalog/dev.yaml", "model catalog file")
	host := fs.Bool("host", false, "check against this host's GPU (nvidia-smi) instead of the catalog's gpu block")
	gpuIndex := fs.Int("gpu-index", 0, "GPU to read with --host (serve's --gpu-index)")
	statePath := fs.String("state", "", "serve's state file, for pinned and disabled models and learned VRAM (default: none, every model on-demand)")
	margin := fs.Int("vram-margin-mib", 512, "VRAM kept free when the budget is derived from the GPU's (serve's --vram-margin-mib)")
	budget := fs.Int("vram-budget-mib", 0, "VRAM the scheduler may reserve (serve's --vram-budget-mib); 0 means the GPU's minus --vram-margin-mib")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if *margin < 0 || *budget < 0 {
		return fmt.Errorf("%w: --vram-margin-mib and --vram-budget-mib must not be negative", errUsage)
	}
	report := func(rs []doctor.Result) error {
		doctor.Print(out, rs)
		if code := doctor.ExitCode(rs); code != 0 {
			return &exitError{code: code}
		}
		return nil
	}
	cat, err := catalog.Load(*path)
	if err != nil {
		return report(doctor.LoadErrors(err))
	}

	var results []doctor.Result
	var t doctor.Target
	switch {
	case *host:
		d, ok := newGPU(*gpuIndex).(gpu.Describer)
		var info gpu.Info
		if ok {
			info, err = d.Info(ctx)
		}
		if !ok || err != nil {
			return report([]doctor.Result{{Check: "gpu", Status: doctor.Fail, Message: fmt.Sprintf("cannot read the GPU: %v", err),
				Fix: "check the NVIDIA driver (vramgate doctor), or drop --host to check against the catalog's gpu block"}})
		}
		results = append(results, doctor.CompareGPU(cat.GPU, info)...)
		t = doctor.Target{Name: info.Name, VRAMMiB: info.MemoryMiB}
		if cc, err := catalog.ParseComputeCap(info.ComputeCap); err == nil {
			t.Compute, t.ComputeKnown = cc, true
		}
	case cat.GPU == nil:
		return fmt.Errorf("%w: %s declares no gpu block: add one, or pass --host", errUsage, *path)
	default:
		cc, _ := catalog.ParseComputeCap(cat.GPU.Compute) // validated by Load
		t = doctor.Target{Name: cat.GPU.Name, Compute: cc, ComputeKnown: true, VRAMMiB: cat.GPU.VRAMMiB}
	}
	t.BudgetMiB = *budget
	if t.BudgetMiB == 0 {
		t.BudgetMiB = t.VRAMMiB - *margin
	}
	if t.BudgetMiB <= 0 || t.BudgetMiB > t.VRAMMiB {
		return fmt.Errorf("%w: a VRAM budget of %d MiB is outside the GPU's %d MiB", errUsage, t.BudgetMiB, t.VRAMMiB)
	}
	st := state.File{}
	if *statePath != "" {
		if st, err = state.Load(*statePath); err != nil {
			return report(append(results, doctor.Result{Check: "state", Status: doctor.Fail, Message: err.Error(),
				Fix: "pass serve's state file (--state), or none"}))
		}
	}
	return report(append(results, doctor.CatalogChecks(ctx, cat, t, st, dryRunCatalog)...))
}
