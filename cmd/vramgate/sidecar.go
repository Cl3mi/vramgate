package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Cl3mi/vramgate/internal/pki"
	"github.com/Cl3mi/vramgate/internal/sidecar"
)

// routeFlag collects repeated --server or --client values.
type routeFlag struct {
	role   sidecar.Role
	routes *[]sidecar.Route
}

func (r routeFlag) String() string { return "" }

func (r routeFlag) Set(v string) error {
	rt, err := sidecar.ParseRoute(r.role, v)
	if err != nil {
		return err
	}
	*r.routes = append(*r.routes, rt)
	return nil
}

// cmdSidecar runs the mTLS sidecar of a component that cannot do mTLS
// itself (Caddy, LiteLLM) in that component's network namespace.
func cmdSidecar(ctx context.Context, stop func(), args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("sidecar", flag.ContinueOnError)
	var routes []sidecar.Route
	certs := fs.String("certs", "", "the service's certificate directory (holding current/{cert,key,ca}.pem), published by vramgate serve --mtls-issue")
	fs.Var(routeFlag{sidecar.Server, &routes}, "server", "repeatable: `<listen>=<upstream>:<port>:<id>[,<id>...]` accepts mTLS from the identities and forwards plain TCP")
	fs.Var(routeFlag{sidecar.Client, &routes}, "client", "repeatable: `<listen>=<upstream>:<port>:<id>` accepts plain TCP on loopback and forwards over mTLS to the identity")
	mode := fs.String("mtls", "required", "server routes: required, or permissive (accept clients without a valid certificate, with a warning each)")
	poll := fs.Duration("mtls-poll", 10*time.Second, "how often to look for a renewed certificate")
	healthListen := fs.String("health-listen", "127.0.0.1:9901", "plain HTTP listener for /healthz (200 while every route accepts and the loaded certificate is valid) and /readyz (200 while the upstreams of the server routes accept TCP)")
	handshake := fs.Duration("handshake-timeout", 10*time.Second, "TLS handshake timeout")
	dial := fs.Duration("dial-timeout", 10*time.Second, "upstream connect timeout")
	maxHandshakes := fs.Int("max-handshakes", 1024, "per server route: connections allowed in the TLS handshake at once; more are closed")
	drain := fs.Duration("drain-timeout", 30*time.Second, "on SIGTERM, how long open connections may finish before they are closed")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	m, err := pki.ParseMode(*mode, false)
	switch {
	case err != nil:
		return fmt.Errorf("%w: --mtls: %v", errUsage, err) //nolint:errorlint // the usage sentinel is what callers test
	case *certs == "":
		return fmt.Errorf("%w: --certs is required", errUsage)
	case len(routes) == 0:
		return fmt.Errorf("%w: give at least one --server or --client route", errUsage)
	case *poll <= 0 || *handshake <= 0 || *dial <= 0 || *drain <= 0:
		return fmt.Errorf("%w: durations must be positive", errUsage)
	case *maxHandshakes <= 0:
		return fmt.Errorf("%w: --max-handshakes must be positive", errUsage)
	case *healthListen == "":
		return fmt.Errorf("%w: --health-listen must be set", errUsage)
	}
	// Validate the routes before touching the certificates.
	cfg := sidecar.Config{Routes: routes, Source: pki.StaticSource(nil), Mode: m, Log: log,
		HandshakeTimeout: *handshake, DialTimeout: *dial, MaxHandshakes: *maxHandshakes}
	if _, err := sidecar.New(cfg); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err) //nolint:errorlint // as above
	}
	w, err := pki.NewWatcher(*certs, log, nil)
	if err != nil {
		return err
	}
	cfg.Source = w
	p, err := sidecar.New(cfg)
	if err != nil {
		return err
	}
	if err := p.Listen(ctx); err != nil {
		return err
	}
	healthLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", *healthListen)
	if err != nil {
		_ = p.Shutdown(context.Background())
		return fmt.Errorf("health listener: %w", err)
	}
	var local []string
	for _, r := range routes {
		if r.Role == sidecar.Server {
			local = append(local, r.Upstream)
		}
	}
	healthSrv := &http.Server{Handler: sidecarHealth(w, p.Err, local, time.Now), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	go w.Run(watchCtx, *poll)
	errc := make(chan error, 2)
	go func() { errc <- p.Serve() }()
	go func() { errc <- healthSrv.Serve(healthLn) }()
	for i := range routes {
		log.Info("sidecar listening", "role", routes[i].Role, "addr", p.Addr(i).String(), "upstream", routes[i].Upstream, "mtls", m)
	}

	var serveErr error
	select {
	case <-ctx.Done():
		// Restore default signal handling: a second interrupt terminates.
		stop()
	case serveErr = <-errc:
	}
	log.Info("sidecar draining", "timeout", *drain)
	drainCtx, cancel := context.WithTimeout(context.Background(), *drain)
	defer cancel()
	if err := p.Shutdown(drainCtx); err != nil {
		log.Warn("sidecar drain timed out; open connections were closed", "err", err.Error())
	}
	_ = healthSrv.Close()
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return serveErr
}

// sidecarHealth answers /healthz with 200 while every route accepts and the
// loaded certificate is valid, and 503 once a route stopped (routes returns
// why) or the certificate expired (renewals stopped reaching us).
//
// /readyz answers 200 while each of upstreams (those of the server routes:
// the component in this network namespace) accepts a TCP connection, else
// 503 naming the ones that do not. It is not the container healthcheck: the
// sidecar owns the network namespace and starts before its component, so
// its own health cannot wait for it. A 503 that persists while the
// component runs means the component sits in a namespace this sidecar no
// longer has (the sidecar restarted alone): recreate the component.
func sidecarHealth(w *pki.Watcher, routes func() error, upstreams []string, now func() time.Time) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(rw http.ResponseWriter, r *http.Request) {
		var down []string
		for _, addr := range upstreams {
			c, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(r.Context(), "tcp", addr)
			if err != nil {
				down = append(down, fmt.Sprintf("upstream %s: %v", addr, err))
				continue
			}
			_ = c.Close()
		}
		if len(down) > 0 {
			rw.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintln(rw, strings.Join(down, "\n"))
			return
		}
		fmt.Fprintln(rw, "ok")
	})
	mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, _ *http.Request) {
		if m := w.Material(); routes() == nil && now().Before(m.NotAfter) {
			rw.WriteHeader(http.StatusOK)
			return
		}
		rw.WriteHeader(http.StatusServiceUnavailable)
	})
	return mux
}
