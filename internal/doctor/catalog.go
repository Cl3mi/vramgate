package doctor

import (
	"context"
	"errors"
	"fmt"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/state"
)

// Target is the GPU a catalog is checked against: the one it declares or
// the host's.
type Target struct {
	Name string
	// Compute is the GPU's compute capability, if ComputeKnown.
	Compute      catalog.ComputeCap
	ComputeKnown bool
	// VRAMMiB is the GPU's memory and BudgetMiB what the scheduler may
	// reserve of it; 0 when unknown (the fit is not checked).
	VRAMMiB, BudgetMiB int
}

// CatalogChecks checks cat against t: the adapter dry run (with the
// target's VRAM), the compute capabilities, the fit of the models in the
// budget with the modes and learned VRAM of the state file, and pickle
// weights. Each finding is a Result whose Check is its rule.
func CatalogChecks(ctx context.Context, cat *catalog.Catalog, t Target, st state.File,
	dryRun func(ctx context.Context, cat *catalog.Catalog, totalMiB int) error) []Result {
	var out []Result
	if dryRun != nil {
		r := Result{Check: "dry-run", Status: OK, Message: "every model's runtime accepts its entry"}
		if err := dryRun(ctx, cat, t.VRAMMiB); err != nil {
			r = Result{Check: "dry-run", Status: Fail, Message: err.Error(), Fix: fixCatalog}
		}
		out = append(out, r)
	}
	if t.ComputeKnown {
		out = append(out, results(catalog.CheckCompute(cat, t.Compute))...)
	} else {
		out = append(out, Result{Check: "compute", Status: Warn, Message: "the GPU's compute capability is unknown; images are not checked against it",
			Fix: "update the NVIDIA driver (nvidia-smi --query-gpu=compute_cap), or check against the catalog's gpu block"})
	}
	if t.BudgetMiB > 0 {
		in := catalog.FitInput{BudgetMiB: t.BudgetMiB, Pinned: map[string]bool{}, Disabled: map[string]bool{}, LearnedMiB: map[string]int{}}
		for _, m := range cat.Models {
			switch st.Modes[m.ID] {
			case state.Pinned:
				in.Pinned[m.ID] = true
			case state.Disabled:
				in.Disabled[m.ID] = true
			}
			if mib, ok := st.LearnedMiB[state.LearnedKey(m.ID, m.Revision())]; ok {
				in.LearnedMiB[m.ID] = mib
			}
		}
		out = append(out, results(catalog.CheckFit(cat, in))...)
	} else {
		out = append(out, Result{Check: "fit", Status: Skip, Message: "the GPU's memory is unknown; the fit is not checked"})
	}
	return append(out, results(catalog.CheckPickle(cat))...)
}

func results(fs []catalog.Finding) []Result {
	out := make([]Result, len(fs))
	for i, f := range fs {
		out[i] = Result{Check: f.Rule, Status: Status(f.Level), Message: f.Message, Fix: f.Fix}
	}
	return out
}

// CompareGPU compares the GPU a catalog declares with the host's: a
// different compute capability, or less memory, is a warning. Nothing
// when the catalog declares none.
func CompareGPU(declared *catalog.GPU, host gpu.Info) []Result {
	if declared == nil {
		return nil
	}
	const fix = "use the catalog written for this GPU, or adapt this one and its gpu block"
	var r Result
	switch {
	case host.ComputeCap == "":
		r = Result{Status: Warn, Message: fmt.Sprintf("the catalog is for compute %s (%s); this GPU (%s) reports no compute capability", declared.Compute, declared.Name, host.Name), Fix: fix}
	case host.ComputeCap != declared.Compute:
		r = Result{Status: Warn, Message: fmt.Sprintf("the catalog is for compute %s (%s); this GPU (%s) has compute %s", declared.Compute, declared.Name, host.Name, host.ComputeCap), Fix: fix}
	case host.MemoryMiB < declared.VRAMMiB:
		r = Result{Status: Warn, Message: fmt.Sprintf("the catalog is for %d MiB (%s); this GPU (%s) has %d MiB", declared.VRAMMiB, declared.Name, host.Name, host.MemoryMiB), Fix: fix}
	default:
		r = Result{Status: OK, Message: fmt.Sprintf("this GPU (%s, compute %s, %d MiB) matches the catalog's (%s)", host.Name, host.ComputeCap, host.MemoryMiB, declared.Name)}
	}
	r.Check = "gpu"
	return []Result{r}
}

// LoadErrors turns the error of catalog.Load into fail results, one per
// problem.
func LoadErrors(err error) []Result {
	errs := []error{err}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		errs = joined.Unwrap()
	}
	out := make([]Result, len(errs))
	for i, e := range errs {
		out[i] = Result{Check: "catalog", Status: Fail, Message: e.Error(), Fix: fixCatalog}
	}
	return out
}
