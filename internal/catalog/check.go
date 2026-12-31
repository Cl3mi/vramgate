package catalog

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// Level is the verdict of one finding of a catalog check.
type Level string

const (
	LevelOK   Level = "ok"
	LevelWarn Level = "warn"
	LevelFail Level = "fail"
)

// Finding is one result of a catalog rule (compute, fit, pickle). Fix
// says what to do when it is not ok.
type Finding struct {
	Rule    string
	Level   Level
	Message string
	Fix     string
}

// CheckCompute reports the entries whose compute range excludes gpu (fail)
// or that declare none (warn); one ok finding when every entry runs on it.
func CheckCompute(c *Catalog, gpu ComputeCap) []Finding {
	var out []Finding
	for _, m := range c.Models {
		r, ok := m.ComputeRange()
		switch {
		case !ok:
			out = append(out, Finding{"compute", LevelWarn, fmt.Sprintf("%s: no compute range, not checked against compute %s", m.ID, gpu),
				"add compute: to the entry: the compute capabilities its image and weights run on (X.Y, X.Y-A.B or X.Y+)"})
		case !r.Contains(gpu):
			out = append(out, Finding{"compute", LevelFail, fmt.Sprintf("%s: its image runs on compute %s, the GPU has %s", m.ID, r, gpu),
				"use an image built for this GPU and set compute: to match, or use the catalog written for this GPU"})
		}
	}
	if len(out) == 0 {
		out = append(out, Finding{Rule: "compute", Level: LevelOK, Message: fmt.Sprintf("%d models run on compute %s", len(c.Models), gpu)})
	}
	return out
}

// FitInput is what CheckFit checks the catalog against: the scheduler's
// VRAM budget and the modes and learned VRAM of serve's state file, by
// model id. Ids that are not in the catalog are ignored.
type FitInput struct {
	BudgetMiB        int
	Pinned, Disabled map[string]bool
	LearnedMiB       map[string]int
}

// CheckFit reports a model that does not fit the budget on its own, and
// pinned models that leave no room for the largest on-demand one: the
// scheduler could never load it. Disabled models are left out. It ends
// with an ok finding on whether the alias targets fit together (resident)
// or take turns (swap).
func CheckFit(c *Catalog, in FitInput) []Finding {
	need := func(m Model) int { return max(m.VRAMEstimateMiB, in.LearnedMiB[m.ID]) }
	var out []Finding
	var pinned []string
	pinnedMiB, largest, largestMiB := 0, "", 0
	for _, m := range c.Models {
		if in.Disabled[m.ID] {
			continue
		}
		n := need(m)
		if n > in.BudgetMiB {
			out = append(out, Finding{"fit", LevelFail, fmt.Sprintf("%s needs %d MiB, the budget is %d MiB", m.ID, n, in.BudgetMiB),
				"pick a smaller model or a shorter context, or raise the budget (--vram-budget-mib, --vram-margin-mib)"})
		}
		switch {
		case in.Pinned[m.ID]:
			pinned = append(pinned, m.ID)
			pinnedMiB += n
		case n > largestMiB:
			largest, largestMiB = m.ID, n
		}
	}
	if len(pinned) > 0 && pinnedMiB+largestMiB > in.BudgetMiB {
		msg := fmt.Sprintf("pinned %s (%d MiB)", strings.Join(pinned, ", "), pinnedMiB)
		if largest != "" {
			msg += fmt.Sprintf(" and the largest on-demand model %s (%d MiB)", largest, largestMiB)
		}
		out = append(out, Finding{"fit", LevelFail, msg + fmt.Sprintf(" need %d MiB, the budget is %d MiB", pinnedMiB+largestMiB, in.BudgetMiB),
			"make a pinned model on-demand (vramgate models activate --on-demand <id>)"})
	}
	targets := map[string]int{}
	for _, id := range c.Aliases {
		if m, ok := c.Get(id); ok && !in.Disabled[id] {
			targets[id] = need(m)
		}
	}
	sum := 0
	for _, id := range slices.Sorted(maps.Keys(targets)) {
		sum += targets[id]
	}
	verdict := "resident"
	if sum > in.BudgetMiB {
		verdict = "swap"
	}
	out = append(out, Finding{Rule: "fit", Level: LevelOK,
		Message: fmt.Sprintf("aliases: %d models, %d of %d MiB: %s", len(targets), sum, in.BudgetMiB, verdict)})
	return out
}

// pickleProbes are file names of pickle weights that an include pattern
// is matched against.
var pickleProbes = []string{"x.pt", "x.pth", "x.pkl", "x.pickle", "x.ckpt", "pytorch_model.bin", "pytorch_model-00001-of-00002.bin"}

// pickleExts are the extensions of pickle weights (as the store refuses
// them, plus PyTorch's .bin, which the store finds by its content).
var pickleExts = []string{".pt", ".pth", ".pkl", ".pickle", ".ckpt"}

// picklePattern reports whether an include entry names or matches pickle
// weights. CTranslate2's model.bin does not.
func picklePattern(p string) bool {
	base := path.Base(p)
	if slices.Contains(pickleExts, strings.ToLower(path.Ext(base))) {
		return true
	}
	for _, probe := range pickleProbes {
		if ok, _ := path.Match(base, probe); ok {
			return true
		}
	}
	return false
}

// CheckPickle reports entries whose source.include names pickle weights
// without allow_pickle (the store would refuse them at pull, after the
// deploy), and allow_pickle on entries that include none. An entry
// without include (every file of the repo) is not judged.
func CheckPickle(c *Catalog) []Finding {
	var out []Finding
	for _, m := range c.Models {
		if m.InImage() || len(m.Source.Include) == 0 {
			continue
		}
		var risky []string
		for _, p := range m.Source.Include {
			if picklePattern(p) {
				risky = append(risky, p)
			}
		}
		switch {
		case len(risky) > 0 && !m.AllowPickle:
			out = append(out, Finding{"pickle", LevelFail,
				fmt.Sprintf("%s: source.include %s names pickle weights, which can run code when loaded", m.ID, strings.Join(risky, ", ")),
				"use safetensors weights, or set allow_pickle: true after reading the repo at the pinned commit"})
		case len(risky) == 0 && m.AllowPickle:
			out = append(out, Finding{"pickle", LevelWarn, fmt.Sprintf("%s: allow_pickle is set, but source.include names no pickle weights", m.ID),
				"remove allow_pickle"})
		}
	}
	if len(out) == 0 {
		out = append(out, Finding{Rule: "pickle", Level: LevelOK, Message: "no pickle weights without allow_pickle"})
	}
	return out
}
