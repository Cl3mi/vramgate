package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/pki"
)

// freeAddr returns a loopback address that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// publishedCerts publishes a leaf for service and returns its directory.
func publishedCerts(t *testing.T, service string, ttl time.Duration) string {
	t.Helper()
	dir := initCA(t, "pw")
	ca, err := pki.LoadCA(dir, []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := ca.Issue(service, ttl, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	certs := filepath.Join(t.TempDir(), "certs")
	if err := pki.Publish(certs, service, l); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(certs, service)
}

func TestSidecarFlags(t *testing.T) {
	certs := publishedCerts(t, "litellm", time.Hour)
	// Bounded: if a bad flag slipped through, the sidecar would run until
	// the context ends and the case fails instead of hanging the package.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, args := range [][]string{
		{"--server", "0.0.0.0:4443=127.0.0.1:4000:caddy"}, // no --certs
		{"--certs", certs}, // no route
		{"--certs", certs, "--client", "0.0.0.0:18090=vramgate:8090:vramgate"},               // client off loopback
		{"--certs", certs, "--server", "0.0.0.0:4443=127.0.0.1:4000"},                        // no identity
		{"--certs", certs, "--server", "0.0.0.0:4443=127.0.0.1:4000:caddy", "--mtls", "off"}, // no plain mode
		{"--certs", certs, "--server", "0.0.0.0:4443=127.0.0.1:4000:caddy", "--mtls-poll", "0s"},
		{"--certs", certs, "--server", "0.0.0.0:4443=127.0.0.1:4000:caddy", "--max-handshakes", "0"},
		{"--certs", certs, "--server", "0.0.0.0:4443=127.0.0.1:4000:caddy", "extra"},
	} {
		err := run(ctx, func() {}, append([]string{"sidecar"}, args...), &bytes.Buffer{}, discard)
		if exitCode(err) != 2 {
			t.Errorf("%v: %v, want a usage error", args, err)
		}
	}
	err := run(ctx, func() {}, []string{"sidecar", "--certs", t.TempDir(), "--server", "127.0.0.1:0=127.0.0.1:1:caddy"}, &bytes.Buffer{}, discard)
	if err == nil || errors.Is(err, errUsage) {
		t.Errorf("no certificates: %v, want a startup error", err)
	}
}

func TestSidecarRunsAndStops(t *testing.T) {
	certs := publishedCerts(t, "litellm", time.Hour)
	health := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func() {}, []string{"sidecar", "--certs", certs, "--health-listen", health,
			"--server", "127.0.0.1:0=127.0.0.1:1:caddy", "--client", "127.0.0.1:0=127.0.0.1:1:vramgate"}, &bytes.Buffer{}, discard)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get("http://" + health + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("/healthz = %d", resp.StatusCode)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sidecar health listener never answered: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("sidecar exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("sidecar did not stop")
	}
}

func TestSidecarHealthFollowsExpiry(t *testing.T) {
	certs := publishedCerts(t, "litellm", time.Hour)
	now := time.Now()
	w, err := pki.NewWatcher(certs, discard, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	var routeErr error
	h := sidecarHealth(w, func() error { return routeErr }, nil, func() time.Time { return now })
	start := now
	for _, tc := range []struct {
		at       time.Time
		routeErr error
		want     int
	}{{start, nil, 200}, {start, errors.New("route stopped"), 503}, {start.Add(2 * time.Hour), nil, 503}} {
		now, routeErr = tc.at, tc.routeErr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
		if rec.Code != tc.want {
			t.Errorf("at +%v, route error %v: /healthz %d, want %d", tc.at.Sub(start), tc.routeErr, rec.Code, tc.want)
		}
	}
}

// TestSidecarReadyzDialsUpstreams: /readyz reports whether the upstreams of
// the server routes accept TCP (the component in this network namespace);
// /healthz does not depend on them.
func TestSidecarReadyzDialsUpstreams(t *testing.T) {
	certs := publishedCerts(t, "litellm", time.Hour)
	w, err := pki.NewWatcher(certs, discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := up.Addr().String()
	h := sidecarHealth(w, func() error { return nil }, []string{addr}, time.Now)
	get := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Code, rec.Body.String()
	}
	if code, body := get("/readyz"); code != 200 {
		t.Fatalf("/readyz with the upstream listening: %d %s", code, body)
	}
	_ = up.Close()
	if code, body := get("/readyz"); code != 503 || !strings.Contains(body, addr) {
		t.Fatalf("/readyz with the upstream gone: %d %q, want 503 naming %s", code, body, addr)
	}
	if code, _ := get("/healthz"); code != 200 {
		t.Fatalf("/healthz with the upstream gone: %d, want 200", code)
	}
}
