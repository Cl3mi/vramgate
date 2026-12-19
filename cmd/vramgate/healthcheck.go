package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// defaultHealthURL is /healthz on serve's default --health-listen.
const defaultHealthURL = "http://127.0.0.1:8091/healthz"

// healthcheckTimeout bounds the whole check; tests shorten it.
var healthcheckTimeout = 3 * time.Second

// cmdHealthcheck exits 0 when the gateway answers 200 on its health
// endpoint. The orchestrator image is distroless (no curl), so the compose
// healthcheck runs the binary itself.
func cmdHealthcheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	target := fs.String("url", defaultHealthURL, "health endpoint (serve's --health-listen, or a sidecar's)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if u, err := url.Parse(*target); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%w: --url must be an http(s) URL, got %q", errUsage, *target)
	}
	ctx, cancel := context.WithTimeout(ctx, healthcheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, *target, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: GET %s: %s", *target, resp.Status)
	}
	return nil
}
