package pki

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// identityServer serves the identity each request's connection verified,
// behind ServerConfig in mode; wrap wraps the TCP listener.
func identityServer(t *testing.T, src Source, mode Mode, now Clock, wrap func(net.Listener) net.Listener) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "[%s]", PeerIdentity(r.Context()))
		}),
		ConnContext:       ConnContext,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = srv.Serve(tls.NewListener(wrap(ln), ServerConfig(src, mode, []string{"litellm", "prometheus"}, discard, now)))
	}()
	t.Cleanup(func() { _ = srv.Close() })
	return "https://" + ln.Addr().String() + "/"
}

func identityOf(t *testing.T, url string, cfg *tls.Config) string {
	t.Helper()
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 10 * time.Second}
	defer cl.CloseIdleConnections()
	resp, err := cl.Get(url)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func TestPeerIdentityIsWhatTheHandshakeVerified(t *testing.T) {
	ca, _ := newTestCA(t)
	foreign, _ := newTestCA(t)
	now := Clock(func() time.Time { return t0.Add(time.Minute) })
	server := StaticSource(material(t, ca, "vramgate"))
	client := func(src Source) *tls.Config { return ClientConfig(src, "vramgate", now) }
	litellm := client(StaticSource(material(t, ca, "litellm")))
	prometheus := client(StaticSource(material(t, ca, "prometheus")))
	caddy := client(StaticSource(material(t, ca, "caddy")))
	// A prometheus certificate from another CA: no identity, even in
	// permissive mode.
	forgedCert := material(t, foreign, "prometheus").Cert
	forged := &tls.Config{ //nolint:gosec // test: the forger does not care whom it talks to
		InsecureSkipVerify: true, MinVersion: tls.VersionTLS13,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return forgedCert, nil },
	}
	noCert := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13} //nolint:gosec // test: a client without a certificate

	required := identityServer(t, server, Required, now, IdentityListener)
	if got := identityOf(t, required, litellm); got != "[litellm]" {
		t.Errorf("required, litellm: %s", got)
	}
	if got := identityOf(t, required, prometheus); got != "[prometheus]" {
		t.Errorf("required, prometheus: %s", got)
	}
	permissive := identityServer(t, server, Permissive, now, IdentityListener)
	for _, tc := range []struct {
		name string
		cfg  *tls.Config
		want string
	}{
		{"litellm", litellm, "[litellm]"},
		{"prometheus", prometheus, "[prometheus]"},
		{"no certificate", noCert, "[]"},
		{"identity not allowed", caddy, "[]"},
		{"foreign CA", forged, "[]"},
	} {
		if got := identityOf(t, permissive, tc.cfg); got != tc.want {
			t.Errorf("permissive, %s: %s, want %s", tc.name, got, tc.want)
		}
	}
	// Without IdentityListener nothing is recorded.
	plain := identityServer(t, server, Required, now, func(ln net.Listener) net.Listener { return ln })
	if got := identityOf(t, plain, litellm); got != "[]" {
		t.Errorf("without IdentityListener: %s", got)
	}
	if got := PeerIdentity(context.Background()); got != "" {
		t.Errorf("context without a connection: %q", got)
	}
}
