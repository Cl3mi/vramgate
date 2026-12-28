package main

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/health"
	"github.com/Cl3mi/vramgate/internal/metrics"
	"github.com/Cl3mi/vramgate/internal/pki"
)

// fakeAPI answers 418 for every model route, so a test can tell it from
// the authorization's 403.
var fakeAPI = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })

func fakeModels(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
}

func testRegistry() *metrics.Registry {
	reg := metrics.NewRegistry()
	reg.Counter("vramgate_test_total", "A test counter.").Inc()
	return reg
}

// startAPI serves serve's API handler and server setup behind its mTLS in
// mode, issuing leaves for litellm, prometheus and caddy (the default
// --mtls-allow admits the first two). It returns the base URL and the
// client configurations by name, including a client without a certificate
// and one with a prometheus certificate from another CA.
func startAPI(t *testing.T, mode string) (string, map[string]*tls.Config) {
	t.Helper()
	stateDir := t.TempDir()
	pass := passFile(t, "pw")
	if err := pki.InitCA(filepath.Join(stateDir, "pki"), filepath.Join(t.TempDir(), "root"), stateDir, []byte("root pw"), []byte("pw"), time.Now()); err != nil {
		t.Fatal(err)
	}
	f, err := parseServeFlags(t, "--state", filepath.Join(stateDir, "state.json"), "--mtls", mode,
		"--ca-passphrase-file", pass, "--mtls-issue", "litellm,prometheus,caddy", "--mtls-leaf-ttl", "1h")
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
	srv := apiServer(f.listen, apiHandler(m.mode, fakeAPI, fakeModels, testRegistry().Handler()))
	go func() { _ = srv.Serve(m.listener(ln, discard)) }()
	t.Cleanup(func() { _ = srv.Close() })

	clients := map[string]*tls.Config{
		"none":              {InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}, //nolint:gosec // test: a client without a certificate
		"forged prometheus": forgedClient(t, "prometheus"),
	}
	for _, id := range []string{"litellm", "prometheus", "caddy"} {
		w, err := pki.NewWatcher(filepath.Join(stateDir, "certs", id), discard, nil)
		if err != nil {
			t.Fatal(err)
		}
		clients[id] = pki.ClientConfig(w, ownIdentity, nil)
	}
	return "https://" + ln.Addr().String(), clients
}

// forgedClient presents a certificate for id from a CA of its own.
func forgedClient(t *testing.T, id string) *tls.Config {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pki")
	if err := pki.InitCA(dir, filepath.Join(t.TempDir(), "root"), "", []byte("r"), []byte("p"), time.Now()); err != nil {
		t.Fatal(err)
	}
	ca, err := pki.LoadCA(dir, []byte("p"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := ca.Issue(id, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	mat, err := pki.NewMaterial(l.ChainPEM, l.KeyPEM, l.RootPEM)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{ //nolint:gosec // test: the forger does not check the server
		InsecureSkipVerify: true, MinVersion: tls.VersionTLS13,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return mat.Cert, nil },
	}
}

// refused is the result of a call whose handshake the server refused.
const refused = -1

// call sends one request and returns its status (refused if the TLS
// handshake failed) and, for a 403, the OpenAI error code.
func call(t *testing.T, cfg *tls.Config, method, url string) (int, string, string) {
	t.Helper()
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 10 * time.Second}
	defer cl.CloseIdleConnections()
	req, err := http.NewRequest(method, url, strings.NewReader(`{"model":"chat"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return refused, "", ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if resp.StatusCode == http.StatusForbidden && json.Unmarshal(body, &e) != nil {
		t.Errorf("%s %s: 403 without an OpenAI error body: %s", method, url, body)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), e.Error.Code
}

// TestAPIAuthorizationPerPath: /metrics only for prometheus and the data
// API only for litellm; in permissive mode a client without a verified
// identity (no certificate, an identity not allowed, a foreign CA) still
// reaches the data API, which is what permissive is for, but never
// /metrics.
func TestAPIAuthorizationPerPath(t *testing.T) {
	type request struct {
		client, method, path string
		want                 int
	}
	common := []request{
		{"litellm", "POST", "/v1/chat/completions", http.StatusTeapot},
		{"litellm", "GET", "/v1/models", http.StatusOK},
		{"litellm", "GET", "/metrics", http.StatusForbidden},
		{"litellm", "GET", "/nope", http.StatusNotFound},
		{"prometheus", "GET", "/metrics", http.StatusOK},
		{"prometheus", "POST", "/v1/chat/completions", http.StatusForbidden},
		{"prometheus", "GET", "/v1/models", http.StatusForbidden},
		{"prometheus", "GET", "/metrics/", http.StatusForbidden},
		{"prometheus", "GET", "/nope", http.StatusForbidden},
	}
	for _, tc := range []struct {
		mode     string
		requests []request
	}{
		{"required", append(common,
			request{"none", "POST", "/v1/chat/completions", refused},
			request{"caddy", "POST", "/v1/chat/completions", refused},
			request{"forged prometheus", "GET", "/metrics", refused},
		)},
		{"permissive", append(common,
			request{"none", "POST", "/v1/chat/completions", http.StatusTeapot},
			request{"none", "GET", "/metrics", http.StatusForbidden},
			request{"caddy", "POST", "/v1/chat/completions", http.StatusTeapot},
			request{"caddy", "GET", "/metrics", http.StatusForbidden},
			request{"forged prometheus", "GET", "/metrics", http.StatusForbidden},
			request{"forged prometheus", "POST", "/v1/chat/completions", http.StatusTeapot},
		)},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			base, clients := startAPI(t, tc.mode)
			for _, r := range tc.requests {
				got, ct, code := call(t, clients[r.client], r.method, base+r.path)
				if got != r.want {
					t.Errorf("%s: %s %s = %d, want %d", r.client, r.method, r.path, got, r.want)
				}
				if got == http.StatusForbidden && code != "forbidden" {
					t.Errorf("%s: %s %s: error code %q, want forbidden", r.client, r.method, r.path, code)
				}
				if r.path == "/metrics" && got == http.StatusOK && ct != metrics.ContentType {
					t.Errorf("/metrics Content-Type %q", ct)
				}
			}
		})
	}
}

// TestMetricsWithMTLSOff: without mTLS the API listener has no /metrics;
// the loopback health listener serves it.
func TestMetricsWithMTLSOff(t *testing.T) {
	reg := testRegistry()
	api := httptest.NewServer(apiHandler(pki.Off, fakeAPI, fakeModels, reg.Handler()))
	defer api.Close()
	hl := httptest.NewServer(healthHandler(staticHealth(health.Report{}), reg.Handler()))
	defer hl.Close()
	resp, err := http.Get(api.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("API /metrics with mTLS off: %d, want 404", resp.StatusCode)
	}
	resp, err = http.Get(hl.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != metrics.ContentType || !strings.Contains(string(body), "vramgate_test_total 1") {
		t.Errorf("health listener /metrics: %d %q %s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	// With mTLS on, the unauthenticated health listener does not serve it.
	nometrics := httptest.NewServer(healthHandler(staticHealth(health.Report{}), nil))
	defer nometrics.Close()
	resp, err = http.Get(nometrics.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("health listener /metrics with mTLS on: %d, want 404", resp.StatusCode)
	}
}
