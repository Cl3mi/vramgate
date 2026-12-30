package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	check := func(args ...string) error {
		return run(context.Background(), func() {}, append([]string{"healthcheck"}, args...), &bytes.Buffer{}, discard)
	}
	if err := check("--url", srv.URL+"/healthz"); err != nil {
		t.Fatalf("healthy: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := check("--url", srv.URL+"/healthz"); err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "503") {
		t.Fatalf("unhealthy: %v, want an error naming the status", err)
	}
	srv.Close()
	if err := check("--url", srv.URL+"/healthz"); err == nil || errors.Is(err, errUsage) {
		t.Fatalf("unreachable: %v, want an error", err)
	}
	for _, args := range [][]string{{"--url", "127.0.0.1:8090/healthz"}, {"--url", "unix:///run/x"}, {"extra"}} {
		if err := check(args...); !errors.Is(err, errUsage) {
			t.Errorf("%v: %v, want errUsage", args, err)
		}
	}
}

func TestHealthcheckTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	orig := healthcheckTimeout
	healthcheckTimeout = 50 * time.Millisecond
	t.Cleanup(func() { healthcheckTimeout = orig })
	err := run(context.Background(), func() {}, []string{"healthcheck", "--url", srv.URL}, &bytes.Buffer{}, discard)
	if err == nil || errors.Is(err, errUsage) {
		t.Fatalf("hanging server: %v, want a timeout error", err)
	}
}

func TestServeRuntimeGPUDefaultsToTrue(t *testing.T) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var f serveFlags
	f.register(fs)
	if fl := fs.Lookup("runtime-gpu"); fl == nil || fl.DefValue != "true" {
		t.Fatalf("--runtime-gpu = %+v, want a flag defaulting to true", fl)
	}
	if err := fs.Parse([]string{"--runtime-gpu=false"}); err != nil || f.runtimeGPU {
		t.Fatalf("--runtime-gpu=false: %v, runtimeGPU = %v", err, f.runtimeGPU)
	}
}

func TestServePrefetchImagesDefaultsToTrue(t *testing.T) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var f serveFlags
	f.register(fs)
	if fl := fs.Lookup("prefetch-images"); fl == nil || fl.DefValue != "true" {
		t.Fatalf("--prefetch-images = %+v, want a flag defaulting to true", fl)
	}
	if err := fs.Parse([]string{"--prefetch-images=false"}); err != nil || f.prefetchImages {
		t.Fatalf("--prefetch-images=false: %v, prefetchImages = %v", err, f.prefetchImages)
	}
}

// The container healthcheck runs `vramgate healthcheck` without flags: its
// default must hit serve's default health listener.
func TestHealthcheckDefaultMatchesHealthListen(t *testing.T) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var f serveFlags
	f.register(fs)
	if want := "http://" + fs.Lookup("health-listen").DefValue + "/healthz"; defaultHealthURL != want {
		t.Fatalf("healthcheck default %q, want %q", defaultHealthURL, want)
	}
}
