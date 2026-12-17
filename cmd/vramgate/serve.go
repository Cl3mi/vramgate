package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/adapter/llamacpp"
	"github.com/Cl3mi/vramgate/internal/backend/docker"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/lifecycle"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/store"
)

func cmdServe(ctx context.Context, stop func(), args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var sf storeFlags
	sf.register(fs)
	listen := fs.String("listen", "127.0.0.1:8090", "address of the OpenAI-compatible API")
	dockerHost := fs.String("docker-host", envOr("DOCKER_HOST", "unix:///var/run/docker.sock"), "Docker Engine API (unix:// or tcp://)")
	network := fs.String("runtime-network", "", "Docker network for runtimes; empty publishes runtime ports on 127.0.0.1 (development)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	cat, err := catalog.Load(sf.catalog)
	if err != nil {
		return err
	}
	dc, err := docker.NewClient(*dockerHost)
	if err != nil {
		return err
	}
	storeDir, err := sf.storeDir()
	if err != nil {
		return err
	}
	st := store.New(storeDir)
	adapters := adapter.Registry{"llamacpp": llamacpp.Adapter{}}
	if err := validateCatalog(cat, adapters); err != nil {
		return err
	}
	// Bind first: a second instance on the same port must fail before it
	// touches the first instance's containers in Cleanup.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", *listen)
	if err != nil {
		return err
	}
	mgr := lifecycle.New(cat, st, docker.New(dc, *network), adapters, log)
	if err := mgr.Cleanup(ctx); err != nil {
		_ = ln.Close()
		return err
	}

	srv := &http.Server{
		Addr:              *listen,
		Handler:           newMux(proxy.New(mgr, log), modelsHandler(cat, st)),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: responses stream for as long as the model generates;
		// per-model request timeouts bound them instead.
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	log.Info("serving", "addr", ln.Addr().String(), "models", len(cat.Models))

	var serveErr error
	select {
	case <-ctx.Done():
		// Restore default signal handling: a second interrupt terminates.
		stop()
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("http shutdown", "err", err)
	}
	cancel()
	// Separate budget: a slow HTTP drain must not starve the container removal.
	closeCtx, cancelClose := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelClose()
	if err := mgr.Close(closeCtx); err != nil {
		return errors.Join(serveErr, err)
	}
	return serveErr
}

// newMux routes the API. The catch-all matches any method, so unknown paths
// and method mismatches get an OpenAI-format JSON error instead of the mux's
// plain-text 404/405.
func newMux(chat http.Handler, models http.HandlerFunc) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST /v1/", chat)
	mux.HandleFunc("GET /v1/models", models)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		proxy.WriteError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	})
	return mux
}

// validateCatalog dry-runs every model through its adapter so that settings
// the catalog accepts but the adapter rejects fail at startup, not on the
// first request.
func validateCatalog(cat *catalog.Catalog, reg adapter.Registry) error {
	for _, m := range cat.Models {
		a, err := reg.For(m)
		if err != nil {
			return fmt.Errorf("model %s: %w", m.ID, err)
		}
		if _, err := a.ContainerSpec(m, "/validate"); err != nil {
			return fmt.Errorf("model %s: %w", m.ID, err)
		}
	}
	return nil
}

// modelsHandler answers GET /v1/models with the models that are pulled.
func modelsHandler(cat *catalog.Catalog, st *store.Store) http.HandlerFunc {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		resp := struct {
			Object string  `json:"object"`
			Data   []model `json:"data"`
		}{Object: "list", Data: []model{}}
		for _, m := range cat.Models {
			man, err := st.Manifest(m)
			if err != nil {
				continue
			}
			var created int64
			if !man.PulledAt.IsZero() {
				created = man.PulledAt.Unix()
			}
			resp.Data = append(resp.Data, model{ID: m.ID, Object: "model", Created: created, OwnedBy: "vramgate"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
