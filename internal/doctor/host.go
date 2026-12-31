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
	if env.ValidateCatalog != nil {
		if err := env.ValidateCatalog(ctx, cat, 0); err != nil {
			return Result{Status: Fail, Message: fmt.Sprintf("%s: %v", env.CatalogPath, err), Fix: fixCatalog}
		}
	}
	return Result{Status: OK, Message: fmt.Sprintf("%s: %s, %s", env.CatalogPath, plural(len(cat.Models), "model"), plural(len(cat.Aliases), "alias"))}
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
