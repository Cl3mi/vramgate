package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/health"
	"github.com/Cl3mi/vramgate/internal/pki"
	"github.com/Cl3mi/vramgate/internal/state"
)

// minFree is the free space below which the store check warns.
const minFree = 20 << 30

// checkDisk: the model store's filesystem has 20 GiB free. A store that
// does not exist yet is judged by its nearest existing parent.
func checkDisk(_ context.Context, env *Env) Result {
	dir, note := env.StoreDir, ""
	for {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if dir != env.StoreDir {
		note = fmt.Sprintf(" (%s does not exist yet; models pull creates it)", env.StoreDir)
	}
	free, err := env.FreeBytes(dir)
	if err != nil {
		return Result{Status: Warn, Message: fmt.Sprintf("free space of %s: %v", dir, err), Fix: "check --store"}
	}
	msg := fmt.Sprintf("%.1f GiB free in %s%s", float64(free)/(1<<30), dir, note)
	if free < minFree {
		return Result{Status: Warn, Message: msg,
			Fix: "free disk space or put the store on a larger disk (--store): a model takes from 1 to well over 20 GiB, and a pull needs room for all of it"}
	}
	return Result{Status: OK, Message: msg}
}

// Clock skew limits: leaves are backdated pki.Backdate against skew.
const clockWarn = time.Minute

// checkClock compares the clock with the Date of an HTTPS answer, only
// when doctor may go online.
func checkClock(ctx context.Context, env *Env) Result {
	if !env.Online {
		return Result{Status: Skip, Message: "offline: --online compares the clock with " + env.TimeURL}
	}
	remote, err := env.HTTPDate(ctx, env.TimeURL)
	if err != nil {
		return Result{Status: Warn, Message: fmt.Sprintf("no time from %s: %v", env.TimeURL, err), Fix: "check the network (HTTPS_PROXY) or pass another --time-url"}
	}
	skew := env.Now().Sub(remote)
	where := "ahead of"
	if skew < 0 {
		skew, where = -skew, "behind"
	}
	msg := fmt.Sprintf("%s %s %s", skew.Round(time.Second), where, env.TimeURL)
	fix := "synchronise the clock (timedatectl set-ntp true, or chrony): leaves are backdated only " + pki.Backdate.String() + ", and TLS to the model hub checks certificate dates"
	switch {
	case skew >= pki.Backdate:
		return Result{Status: Fail, Message: msg, Fix: fix}
	case skew >= clockWarn:
		return Result{Status: Warn, Message: msg, Fix: fix}
	}
	return Result{Status: OK, Message: msg}
}

const fixCatalog = "correct the catalog (--catalog); catalog/dev.yaml and catalog/prod.yaml are complete examples"

// checkCatalog: the catalog parses, validates and passes the runtime
// adapters' dry run, as at serve's start.
func checkCatalog(ctx context.Context, env *Env) Result {
	cat, err := catalog.Load(env.CatalogPath)
	if err != nil {
		return Result{Status: Fail, Message: err.Error(), Fix: fixCatalog}
	}
	var w worst
	t := Target{}
	if env.GPU != nil {
		info, err := env.GPU(ctx)
		if err != nil {
			w.add(Warn, fmt.Sprintf("GPU not read (%v); images are not checked against it", err), "the nvidia-driver check says why")
		} else {
			for _, r := range CompareGPU(cat.GPU, info) {
				if r.Status != OK {
					w.add(r.Status, r.Message, r.Fix)
				}
			}
			t = Target{Name: info.Name, VRAMMiB: info.MemoryMiB}
			if cc, err := catalog.ParseComputeCap(info.ComputeCap); err == nil {
				t.Compute, t.ComputeKnown = cc, true
			}
		}
	}
	if t.VRAMMiB == 0 && cat.GPU != nil {
		t.VRAMMiB = cat.GPU.VRAMMiB
	}
	if t.VRAMMiB > env.VRAMMarginMiB {
		t.BudgetMiB = t.VRAMMiB - env.VRAMMarginMiB
	}
	st, err := state.Load(env.StatePath)
	if env.StatePath == "" {
		st, err = state.File{}, nil
	}
	if err != nil {
		w.add(Warn, err.Error(), "pass serve's state file (--state)")
	}
	for _, r := range CatalogChecks(ctx, cat, t, st, env.ValidateCatalog) {
		// A catalog without compute ranges is not a host problem: only
		// catalog check warns about it. Without a GPU reader there is
		// nothing to check against.
		if r.Check == "compute" && r.Status == Warn && (t.ComputeKnown || env.GPU == nil) {
			continue
		}
		if r.Status == Warn || r.Status == Fail {
			w.add(r.Status, r.Message, r.Fix)
		}
	}
	if w.Status != "" {
		w.Message = env.CatalogPath + ": " + w.Message
		return w.Result
	}
	msg := fmt.Sprintf("%s: %s, %s", env.CatalogPath, plural(len(cat.Models), "model"), plural(len(cat.Aliases), "alias"))
	if t.ComputeKnown {
		msg += ", checked against compute " + t.Compute.String()
	}
	return Result{Status: OK, Message: msg}
}

func plural(n int, word string) string {
	switch {
	case n == 1:
		return "1 " + word
	case strings.HasSuffix(word, "s"):
		return fmt.Sprintf("%d %ses", n, word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// checkGateway reports the running gateway's aggregate health, if one
// answers on the admin socket.
func checkGateway(ctx context.Context, env *Env) Result {
	r, err := env.Health(ctx)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED):
		return Result{Status: Skip, Message: "no gateway answers on " + env.AdminSocket}
	case err != nil:
		return Result{Status: Warn, Message: err.Error(), Fix: "run doctor as a member of the admin socket's group, or pass --admin-socket"}
	}
	msg := string(r.Level())
	if r.MTLS != "" {
		msg += " (mTLS " + r.MTLS + ")"
	}
	if len(r.Reasons) > 0 {
		msg += ": " + strings.Join(r.Reasons, "; ")
	}
	fix := "the reasons say what to do; vramgate health lists them with the certificates, the gateway's log has the details"
	switch r.Level() {
	case health.Failing:
		return Result{Status: Fail, Message: msg, Fix: fix}
	case health.Degraded:
		return Result{Status: Warn, Message: msg, Fix: fix}
	}
	return Result{Status: OK, Message: msg}
}
