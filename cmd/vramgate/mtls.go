package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/health"
	"github.com/Cl3mi/vramgate/internal/pki"
)

// ownIdentity is the orchestrator's own service name.
const ownIdentity = "vramgate"

// minLeafTTL keeps leaf rotation sane in production; the integration test
// uses internal/pki directly with seconds-long leaves.
const minLeafTTL = time.Minute

// mtlsFlags are serve's flags for mTLS and the health listener.
type mtlsFlags struct {
	mode               string
	pkiDir, certsDir   string
	passFile           string
	issue, allow       string
	leafTTL            time.Duration
	healthListen       string
	issueList, allowed []string // parsed by validate
}

func (f *mtlsFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.mode, "mtls", "off", "mTLS on --listen: off (plain HTTP, host development), permissive or required")
	fs.StringVar(&f.pkiDir, "pki-dir", "", "CA directory made by vramgate ca init (default <dir of --state>/pki)")
	fs.StringVar(&f.passFile, "ca-passphrase-file", "/run/secrets/ca_passphrase", "file holding the CA key passphrase")
	fs.StringVar(&f.certsDir, "mtls-certs-dir", "", "where the leaves of --mtls-issue are published, as <dir>/<service>/current/{cert,key,ca}.pem (default <dir of --state>/certs)")
	fs.StringVar(&f.issue, "mtls-issue", "", "comma-separated services to issue and renew leaves for, e.g. caddy,litellm")
	fs.StringVar(&f.allow, "mtls-allow", "litellm,prometheus", "comma-separated identities allowed to call --listen: litellm (the data API, /v1/...), prometheus (/metrics) or both")
	fs.DurationVar(&f.leafTTL, "mtls-leaf-ttl", 168*time.Hour, "leaf certificate lifetime (at least 1m); leaves renew at 2/3 of it")
	fs.StringVar(&f.healthListen, "health-listen", "127.0.0.1:8091", "plain HTTP listener for /healthz (liveness) and /readyz (aggregate health)")
}

func (f *mtlsFlags) validate() error {
	mode, err := pki.ParseMode(f.mode, true)
	if err != nil {
		return fmt.Errorf("%w: --mtls: %v", errUsage, err) //nolint:errorlint // the usage sentinel is what callers test
	}
	if f.healthListen == "" {
		return fmt.Errorf("%w: --health-listen must be set (the container healthcheck uses it)", errUsage)
	}
	if f.issueList, err = pki.ParseServices(f.issue); err != nil {
		return fmt.Errorf("%w: --mtls-issue: %v", errUsage, err) //nolint:errorlint // as above
	}
	if slices.Contains(f.issueList, ownIdentity) {
		return fmt.Errorf("%w: --mtls-issue: %q is the orchestrator's own identity", errUsage, ownIdentity)
	}
	if mode == pki.Off {
		if len(f.issueList) > 0 {
			return fmt.Errorf("%w: --mtls-issue needs --mtls permissive or required", errUsage)
		}
		return nil
	}
	if f.allowed, err = pki.ParseServices(f.allow); err != nil || len(f.allowed) == 0 {
		return fmt.Errorf("%w: --mtls-allow must list identities: %v", errUsage, err) //nolint:errorlint // as above
	}
	for _, id := range f.allowed {
		if !slices.Contains(apiIdentities, id) {
			return fmt.Errorf("%w: --mtls-allow: %q may call no path of the API (litellm the data API, prometheus /metrics)", errUsage, id)
		}
	}
	if f.leafTTL < minLeafTTL {
		return fmt.Errorf("%w: --mtls-leaf-ttl must be at least %s", errUsage, minLeafTTL)
	}
	return nil
}

func (f *mtlsFlags) pkiDirFor(statePath string) string {
	if f.pkiDir != "" {
		return f.pkiDir
	}
	return filepath.Join(filepath.Dir(statePath), "pki")
}

func (f *mtlsFlags) certsDirFor(statePath string) string {
	if f.certsDir != "" {
		return f.certsDir
	}
	return filepath.Join(filepath.Dir(statePath), "certs")
}

// mtlsServer is the orchestrator's mTLS for one serve run.
type mtlsServer struct {
	mode   pki.Mode
	allow  []string
	pkiDir string
	// dataDir (the directory of --state) and pkiDir are searched for root
	// keys, storeDir is not.
	dataDir, storeDir string
	issuer            *pki.Issuer // nil when off
}

// setup loads the CA (so a wrong passphrase fails before anything binds)
// and prepares the issuer; nothing is issued yet. storeDir is the model
// store, which health does not search for root keys.
func (f *mtlsFlags) setup(statePath, storeDir string, log *slog.Logger) (*mtlsServer, error) {
	m := &mtlsServer{mode: pki.Mode(f.mode), allow: f.allowed}
	if m.mode == pki.Off {
		return m, nil
	}
	pass, err := pki.ReadPassphraseFile(f.passFile)
	if err != nil {
		return nil, err
	}
	m.pkiDir, m.dataDir, m.storeDir = f.pkiDirFor(statePath), filepath.Dir(statePath), storeDir
	ca, err := pki.LoadCA(m.pkiDir, pass)
	if err != nil {
		return nil, fmt.Errorf("load CA (run vramgate ca init first): %w", err)
	}
	m.issuer, err = pki.NewIssuer(pki.IssuerConfig{
		CA: ca, Own: ownIdentity, Services: f.issueList, CertsDir: f.certsDirFor(statePath), TTL: f.leafTTL, Log: log,
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

// start issues every leaf once.
func (m *mtlsServer) start() error {
	if m.issuer == nil {
		return nil
	}
	return m.issuer.Start()
}

// run renews leaves until ctx ends.
func (m *mtlsServer) run(ctx context.Context) {
	if m.issuer != nil {
		m.issuer.Run(ctx)
	}
}

// listener wraps ln in TLS with the orchestrator's own leaf, accepting the
// --mtls-allow identities, and keeps each connection's verified identity
// for authorize; with mTLS off it returns ln.
func (m *mtlsServer) listener(ln net.Listener, log *slog.Logger) net.Listener {
	if m.issuer == nil {
		return ln
	}
	return tls.NewListener(pki.IdentityListener(ln), pki.ServerConfig(m.issuer, m.mode, m.allow, log, nil))
}

// Health is the orchestrator's aggregate health (admin.HealthSource).
func (m *mtlsServer) Health() health.Report {
	r := health.Report{Status: health.OK, MTLS: string(m.mode)}
	if m.mode == pki.Permissive {
		r.Degrade("mTLS is permissive: clients without a valid certificate are accepted")
	}
	if m.issuer != nil {
		m.issuer.Check(&r)
	}
	if m.pkiDir != "" {
		for _, key := range m.rootKeys() {
			r.Degrade("a root CA key %s is where the orchestrator can read it: move it off this machine (vramgate ca status)", key)
		}
	}
	return r
}

// rootKeys finds the root keys in the data directory and the pki dir (if
// it lies elsewhere), each once.
func (m *mtlsServer) rootKeys() []string {
	var keys []string
	for _, dir := range []string{m.dataDir, m.pkiDir} {
		for _, key := range pki.FindRootKeys(dir, m.storeDir) {
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

// healthHandler serves the plain health listener: /healthz answers 200
// while the process runs; /readyz returns the aggregate status, 503 when
// failing. The listener is unauthenticated, so /readyz carries only the
// verdict; the reasons (paths, CA state) are on the admin socket
// (vramgate health). metrics, if not nil, is served at /metrics (with
// mTLS off; with mTLS the API listener serves it to Prometheus only).
func healthHandler(h admin.HealthSource, metrics http.Handler) http.Handler {
	mux := http.NewServeMux()
	if metrics != nil {
		mux.Handle("GET "+metricsPath, metrics)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		r := h.Health()
		status := http.StatusOK
		if r.Level() == health.Failing {
			status = http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(struct {
			Status health.Status `json:"status"`
		}{r.Level()})
	})
	return mux
}
