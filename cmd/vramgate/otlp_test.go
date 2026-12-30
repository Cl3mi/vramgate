package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/pki"
	"github.com/Cl3mi/vramgate/internal/trace"
)

func TestServeOTLPFlags(t *testing.T) {
	f, err := parseServeFlags(t)
	if err != nil {
		t.Fatal(err)
	}
	if f.otlp.endpoint != "" || f.otlp.identity != "tempo" {
		t.Fatalf("defaults %+v, want tracing off and identity tempo", f.otlp)
	}
	for _, args := range [][]string{
		{"--otlp-endpoint", "http://tempo:4318"},   // plain HTTP off the host
		{"--otlp-endpoint", "https://traces:4318"}, // https needs the orchestrator's leaf
		{"--otlp-endpoint", "traces:4318"},         // no scheme
		{"--mtls", "required", "--otlp-endpoint", "https://traces:4318", "--otlp-identity", "Tempo"},
	} {
		if _, err := parseServeFlags(t, args...); !errors.Is(err, errUsage) {
			t.Errorf("%v: %v, want errUsage", args, err)
		}
	}
	for _, args := range [][]string{
		{"--otlp-endpoint", "http://127.0.0.1:4318"},
		{"--mtls", "required", "--otlp-endpoint", "https://traces:4318"},
	} {
		if _, err := parseServeFlags(t, args...); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestServeOTLPOff(t *testing.T) {
	f, err := parseServeFlags(t)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.otlp.exporter(&mtlsServer{mode: pki.Off}, newServeMetrics(&catalog.Catalog{}), "test", discard)
	if err != nil || b != nil {
		t.Fatalf("exporter without an endpoint = %v, %v; want none", b, err)
	}
}

// otlpServer records the paths and bodies of the exports it receives.
type otlpServer struct {
	mu     sync.Mutex
	bodies []string
}

func (o *otlpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	o.mu.Lock()
	o.bodies = append(o.bodies, r.URL.Path+" "+string(body))
	o.mu.Unlock()
}

func (o *otlpServer) got() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.Join(o.bodies, "\n")
}

func exportOne(t *testing.T, f *serveFlags, mt *mtlsServer) *serveMetrics {
	t.Helper()
	met := newServeMetrics(&catalog.Catalog{})
	b, err := f.otlp.exporter(mt, met, "compose", discard)
	if err != nil || b == nil {
		t.Fatalf("exporter: %v, %v", b, err)
	}
	_, sp := trace.New(b).Start(context.Background(), "vramgate.load", trace.Internal)
	sp.End()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	return met
}

func TestServeOTLPLoopback(t *testing.T) {
	rec := &otlpServer{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: rec, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	f, err := parseServeFlags(t, "--otlp-endpoint", "http://"+ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	exportOne(t, f, &mtlsServer{mode: pki.Off})
	if got := rec.got(); !strings.HasPrefix(got, "/v1/traces ") || !strings.Contains(got, `"vramgate.load"`) || !strings.Contains(got, `"compose"`) {
		t.Fatalf("collector got %q", got)
	}
}

// TestServeOTLPOverMTLS: with https the exporter presents the
// orchestrator's leaf and accepts only the --otlp-identity server, as
// Tempo's sidecar does in Compose.
func TestServeOTLPOverMTLS(t *testing.T) {
	m, _, certs := startMTLS(t, "required")
	caddy, err := pki.NewWatcher(filepath.Join(certs, "caddy"), discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := &otlpServer{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// A server with caddy's leaf that lets only vramgate in.
	srv := &http.Server{Handler: rec, ReadHeaderTimeout: 5 * time.Second, TLSConfig: pki.ServerConfig(caddy, pki.Required, []string{"vramgate"}, discard, nil)}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	defer srv.Close()
	url := "https://" + ln.Addr().String()

	f, err := parseServeFlags(t, "--mtls", "required", "--otlp-endpoint", url, "--otlp-identity", "caddy")
	if err != nil {
		t.Fatal(err)
	}
	exportOne(t, f, m)
	if got := rec.got(); !strings.Contains(got, `"vramgate.load"`) {
		t.Fatalf("collector got %q over mTLS", got)
	}

	// Expecting another identity: the export fails and is counted.
	f, err = parseServeFlags(t, "--mtls", "required", "--otlp-endpoint", url, "--otlp-identity", "tempo")
	if err != nil {
		t.Fatal(err)
	}
	met := exportOne(t, f, m)
	if got := scrape(t, met); !strings.Contains(got, "vramgate_trace_export_failures_total 1\n") || !strings.Contains(got, "vramgate_trace_spans_dropped_total 1\n") {
		t.Fatalf("a server with the wrong identity was not refused:\n%s", got)
	}
}
