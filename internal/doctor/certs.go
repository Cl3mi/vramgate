package doctor

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Cl3mi/vramgate/internal/pki"
)

// Expiry warnings, as in the gateway's health: 30 days for the
// intermediate, 48 hours for a leaf (a quarter of its life when that is
// shorter than the renewal margin).
const (
	caWarning   = 30 * 24 * time.Hour
	leafWarning = 48 * time.Hour
)

const renewIntermediate = "vramgate ca renew-intermediate (needs the root key), then restart vramgate serve"

// checkCA: the intermediate chains to the root, is not about to expire,
// and the root key is not where the orchestrator can read it.
func checkCA(_ context.Context, env *Env) Result {
	if _, err := os.Stat(env.PKIDir); errors.Is(err, fs.ErrNotExist) {
		return Result{Status: Skip, Message: fmt.Sprintf("no CA in %s: pass --pki-dir if serve's is elsewhere (only serve --mtls permissive or required needs one)", env.PKIDir)}
	}
	now := env.Now()
	st, err := pki.InspectCA(env.PKIDir, "", now)
	if err != nil {
		return Result{Status: Fail, Message: err.Error(), Fix: "create the CA with vramgate ca init (deploy/compose/README.md, Setup)"}
	}
	var w worst
	left := st.Intermediate.NotAfter.Sub(now)
	switch {
	case left <= 0:
		w.add(Fail, "the intermediate CA expired at "+st.Intermediate.NotAfter.UTC().Format(time.RFC3339), renewIntermediate)
	case st.ChainErr != nil:
		w.add(Fail, fmt.Sprintf("the intermediate does not verify against the root in %s: %v", env.PKIDir, st.ChainErr), renewIntermediate)
	case left < caWarning:
		w.add(Warn, fmt.Sprintf("the intermediate CA expires in %d days", int(left.Hours()/24)), renewIntermediate)
	}
	if st.RootKeyInPKIDir {
		w.add(Warn, fmt.Sprintf("the root key %s is in the pki dir, where the orchestrator can read it", st.RootKey), "move it off this machine (vramgate ca status)")
	}
	if w.Status == "" {
		return Result{Status: OK, Message: fmt.Sprintf("root until %s, intermediate until %s (%d days)",
			st.Root.NotAfter.UTC().Format(time.DateOnly), st.Intermediate.NotAfter.UTC().Format(time.DateOnly), int(left.Hours()/24))}
	}
	return w.Result
}

const renewLeaf = "vramgate serve renews leaves at 2/3 of their life and at its start: check that it runs (vramgate health) and its log"

// checkLeaves: every leaf published under --mtls-certs-dir chains to the
// CA in --pki-dir and is not about to expire.
func checkLeaves(_ context.Context, env *Env) Result {
	entries, err := os.ReadDir(env.CertsDir)
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	switch {
	case errors.Is(err, fs.ErrNotExist) || (err == nil && len(dirs) == 0):
		return Result{Status: Skip, Message: fmt.Sprintf("no certificates in %s: pass --mtls-certs-dir if serve's is elsewhere (serve --mtls-issue publishes them)", env.CertsDir)}
	case err != nil:
		return Result{Status: Warn, Message: fmt.Sprintf("cannot read %s: %v", env.CertsDir, err), Fix: "run doctor as the orchestrator's user, who owns the certificates"}
	}
	now := env.Now()
	var roots *x509.CertPool
	where := "its own ca.pem"
	if st, err := pki.InspectCA(env.PKIDir, "", now); err == nil {
		roots, where = x509.NewCertPool(), "the CA in "+env.PKIDir
		roots.AddCert(st.Root)
	}
	var w worst
	var names []string
	var first *x509.Certificate
	for _, name := range dirs {
		m, err := pki.LoadDir(filepath.Join(env.CertsDir, name))
		if errors.Is(err, fs.ErrPermission) {
			w.add(Warn, fmt.Sprintf("cannot read %s: %v", name, err), "run doctor as the orchestrator's user, who owns the certificates")
			continue
		}
		if err != nil {
			w.add(Fail, fmt.Sprintf("%s: %v", name, err), renewLeaf)
			continue
		}
		names = append(names, name)
		leaf := m.Cert.Leaf
		pool := m.Roots
		if roots != nil {
			pool = roots
		}
		// The chain at the middle of the leaf's life, apart from its expiry.
		mid := leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore) / 2)
		if _, err := pki.VerifyPeer(chainOf(m), pool, x509.ExtKeyUsageClientAuth, []string{m.Identity}, mid); err != nil {
			w.add(Fail, fmt.Sprintf("%s does not chain to %s: %v", name, where, err), "a leaf of an earlier CA: restart vramgate serve, which issues new leaves at its start")
			continue
		}
		left := leaf.NotAfter.Sub(now)
		warn := leafWarning
		if life := leaf.NotAfter.Sub(leaf.NotBefore) - pki.Backdate; warn >= life/3 {
			warn = life / 4
		}
		switch {
		case left <= 0:
			w.add(Fail, fmt.Sprintf("%s expired %s ago", name, human(-left)), renewLeaf)
		case left < warn:
			w.add(Warn, fmt.Sprintf("%s expires in %s", name, human(left)), renewLeaf)
		}
		if first == nil || leaf.NotAfter.Before(first.NotAfter) {
			first = leaf
		}
	}
	if w.Status == "" && first != nil {
		return Result{Status: OK, Message: fmt.Sprintf("%s: the first expires in %s (%s)", strings.Join(names, ", "), human(first.NotAfter.Sub(now)), first.URIs[0].Path[1:])}
	}
	return w.Result
}

// chainOf returns the certificates of m's chain, leaf first.
func chainOf(m *pki.Material) []*x509.Certificate {
	var chain []*x509.Certificate
	for _, der := range m.Cert.Certificate {
		if c, err := x509.ParseCertificate(der); err == nil {
			chain = append(chain, c)
		}
	}
	return chain
}

// human writes durations of two days and more in days and hours.
func human(d time.Duration) string {
	if d >= 48*time.Hour {
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	}
	return d.Round(time.Minute).String()
}
