package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/health"
	"github.com/Cl3mi/vramgate/internal/pki"
)

// parseServeFlags parses serve's flags the way cmdServe does.
func parseServeFlags(t *testing.T, args ...string) (*serveFlags, error) {
	t.Helper()
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(&strings.Builder{})
	var f serveFlags
	f.register(fs)
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return &f, f.validate()
}

func TestServeMTLSFlags(t *testing.T) {
	f, err := parseServeFlags(t, "--state", "/data/state.json")
	if err != nil {
		t.Fatal(err)
	}
	if f.mtls.mode != "off" || f.mtls.healthListen != "127.0.0.1:8091" || f.mtls.leafTTL != 168*time.Hour ||
		f.mtls.allow != "litellm,prometheus" || f.mtls.passFile != "/run/secrets/ca_passphrase" {
		t.Fatalf("defaults: %+v", f.mtls)
	}
	if got := f.mtls.pkiDirFor(f.statePath); got != "/data/pki" {
		t.Errorf("default --pki-dir %q, want /data/pki", got)
	}
	if got := f.mtls.certsDirFor(f.statePath); got != "/data/certs" {
		t.Errorf("default --mtls-certs-dir %q, want /data/certs", got)
	}
	for _, args := range [][]string{
		{"--mtls", "strict"},
		{"--mtls", "required", "--mtls-leaf-ttl", "59s"},
		{"--mtls", "required", "--mtls-issue", "Caddy"},
		{"--mtls", "required", "--mtls-issue", "vramgate"},
		{"--mtls", "required", "--mtls-allow", ""},
		{"--mtls", "required", "--mtls-allow", "litellm,caddy"},
		{"--mtls", "off", "--mtls-issue", "caddy"},
		{"--health-listen", ""},
	} {
		if _, err := parseServeFlags(t, args...); !errors.Is(err, errUsage) {
			t.Errorf("%v: %v, want errUsage", args, err)
		}
	}
	if _, err := parseServeFlags(t, "--mtls", "permissive", "--mtls-issue", "caddy,litellm", "--mtls-leaf-ttl", "1m"); err != nil {
		t.Errorf("valid mTLS flags: %v", err)
	}
}

// startMTLS sets up serve's mTLS for a state directory holding a new CA,
// issuing litellm's leaf, and serves a 200 handler behind it.
func startMTLS(t *testing.T, mode string) (*mtlsServer, string, string) {
	t.Helper()
	stateDir := t.TempDir()
	pkiDir := filepath.Join(stateDir, "pki")
	pass := passFile(t, "pw")
	// The root key directory outside the data directory, as in Compose.
	if err := pki.InitCA(pkiDir, filepath.Join(t.TempDir(), "root"), stateDir, []byte("root pw"), []byte("pw"), time.Now()); err != nil {
		t.Fatal(err)
	}
	f, err := parseServeFlags(t, "--state", filepath.Join(stateDir, "state.json"), "--mtls", mode,
		"--ca-passphrase-file", pass, "--mtls-issue", "litellm,caddy", "--mtls-allow", "litellm", "--mtls-leaf-ttl", "1h")
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.mtls.setup(f.statePath, filepath.Join(stateDir, "models"), discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.start(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(m.listener(ln, discard)) }()
	t.Cleanup(func() { _ = srv.Close() })
	return m, "https://" + ln.Addr().String() + "/", filepath.Join(stateDir, "certs")
}

func get(url string, cfg *tls.Config) error {
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 10 * time.Second}
	defer cl.CloseIdleConnections()
	resp, err := cl.Get(url)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func TestServeMTLSRequired(t *testing.T) {
	m, url, certs := startMTLS(t, "required")
	litellm, err := pki.NewWatcher(filepath.Join(certs, "litellm"), discard, nil)
	if err != nil {
		t.Fatalf("litellm's leaf was not published: %v", err)
	}
	caddy, err := pki.NewWatcher(filepath.Join(certs, "caddy"), discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := get(url, pki.ClientConfig(litellm, "vramgate", nil)); err != nil {
		t.Fatalf("litellm: %v", err)
	}
	if err := get(url, pki.ClientConfig(caddy, "vramgate", nil)); err == nil {
		t.Fatal("caddy (not in --mtls-allow) got through")
	}
	if err := get(url, &tls.Config{InsecureSkipVerify: true}); err == nil { //nolint:gosec // test: a client without a certificate
		t.Fatal("a client without a certificate got through")
	}
	r := m.Health()
	if r.Level() != health.OK || r.MTLS != "required" || len(r.Certificates) != 4 {
		t.Fatalf("health %+v", r)
	}
}

// TestServeHealthRootKeyInDataDir: a root key anywhere in the data
// directory (which the orchestrator mounts whole), the pki dir included and
// under another name, degrades health with the path in the reason; an
// intermediate key and the model store do not.
func TestServeHealthRootKeyInDataDir(t *testing.T) {
	m, _, certs := startMTLS(t, "required")
	data := filepath.Dir(certs)
	interKey, err := os.ReadFile(filepath.Join(data, "pki", pki.IntermediateKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	// A root key file, as far as the scan reads it: its role label.
	rootKey := []byte("-----BEGIN VRAMGATE ENCRYPTED PRIVATE KEY-----\nRole: root\n\nAAAA\n-----END VRAMGATE ENCRYPTED PRIVATE KEY-----\n")
	for _, f := range []struct {
		path     string
		content  []byte
		degraded bool
	}{
		{filepath.Join(data, "pki", pki.RootKeyFile), []byte("x"), true},
		{filepath.Join(data, "ca-root", pki.RootKeyFile), []byte("x"), true},
		{filepath.Join(data, "backup", "ca.key"), rootKey, true},
		{filepath.Join(data, "backup", "intermediate.key"), interKey, false},
		{filepath.Join(data, "models", "m", pki.RootKeyFile), []byte("x"), false},
	} {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.path, f.content, 0o600); err != nil {
			t.Fatal(err)
		}
		r := m.Health()
		if got := r.Level() == health.Degraded && strings.Contains(strings.Join(r.Reasons, "\n"), f.path); got != f.degraded {
			t.Errorf("health with %s: %+v, want degraded naming it: %v", f.path, r, f.degraded)
		}
		if err := os.Remove(f.path); err != nil {
			t.Fatal(err)
		}
		if r := m.Health(); r.Level() != health.OK {
			t.Fatalf("health after removing %s: %+v", f.path, r)
		}
	}
}

func TestServeMTLSPermissive(t *testing.T) {
	m, url, _ := startMTLS(t, "permissive")
	if err := get(url, &tls.Config{InsecureSkipVerify: true}); err != nil { //nolint:gosec // test: a client without a certificate
		t.Fatalf("permissive refused a client without a certificate: %v", err)
	}
	if r := m.Health(); r.Level() != health.Degraded {
		t.Fatalf("permissive health %+v, want degraded", r)
	}
}

func TestServeMTLSOff(t *testing.T) {
	f, err := parseServeFlags(t)
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.mtls.setup(f.statePath, "", discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.start(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if m.listener(ln, discard) != ln {
		t.Fatal("--mtls off wrapped the listener")
	}
	if r := m.Health(); r.Level() != health.OK || r.MTLS != "off" {
		t.Fatalf("health %+v", r)
	}
}

func TestHealthHandler(t *testing.T) {
	for _, tc := range []struct {
		status      health.Status
		readyStatus int
	}{{health.OK, 200}, {health.Degraded, 200}, {health.Failing, 503}} {
		srv := httptest.NewServer(healthHandler(staticHealth(health.Report{Status: tc.status, MTLS: "required",
			Reasons:      []string{"certificate caddy: issue failed: mkdir /srv/vramgate/certs/caddy: permission denied"},
			Certificates: []health.Cert{{Name: "caddy", Error: "mkdir /srv/vramgate/certs/caddy: permission denied"}}}), nil))
		resp, err := http.Get(srv.URL + "/healthz")
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: /healthz %v %v", tc.status, resp, err)
		}
		_ = resp.Body.Close()
		resp, err = http.Get(srv.URL + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		// Only the verdict: reasons and errors (paths, CA state) are for
		// the admin socket, not an unauthenticated listener.
		body, err := io.ReadAll(resp.Body)
		var r map[string]any
		if err == nil {
			err = json.Unmarshal(body, &r)
		}
		if err != nil || resp.StatusCode != tc.readyStatus || r["status"] != string(tc.status) || len(r) != 1 {
			t.Errorf("%s: /readyz %d %s %v; want %d and only the status", tc.status, resp.StatusCode, body, err, tc.readyStatus)
		}
		_ = resp.Body.Close()
		srv.Close()
	}
}

func TestMTLSIssuerRunStops(t *testing.T) {
	m, _, _ := startMTLS(t, "required")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("issuer loop did not stop")
	}
}
