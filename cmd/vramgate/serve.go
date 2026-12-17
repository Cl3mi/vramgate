package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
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

func cmdServe(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var sf storeFlags
	sf.register(fs)
	listen := fs.String("listen", "127.0.0.1:8090", "address of the OpenAI-compatible API")
	dockerHost := fs.String("docker-host", envOr("DOCKER_HOST", "unix:///var/run/docker.sock"), "Docker Engine API (unix:// or tcp://)")
	network := fs.String("runtime-network", "", "Docker network for runtimes; empty publishes runtime ports on 127.0.0.1 (development)")
	if err := fs.Parse(args); err != nil {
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
	st := store.New(sf.store)
	adapters := adapter.Registry{"llamacpp": llamacpp.Adapter{}}
	if err := validateCatalog(cat, adapters); err != nil {
		return err
	}
	mgr := lifecycle.New(cat, st, docker.New(dc, *network), adapters, log)
	if err := mgr.Cleanup(ctx); err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.Handle("POST /v1/", proxy.New(mgr, log))
	mux.HandleFunc("GET /v1/models", modelsHandler(cat, st))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := &http.Server{
		Addr:              *listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: responses stream for as long as the model generates;
		// per-model request timeouts bound them instead.
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("serving", "addr", *listen, "models", len(cat.Models))

	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("http shutdown", "err", err)
	}
	return mgr.Close(shutdownCtx)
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
		OwnedBy string `json:"owned_by"`
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		resp := struct {
			Object string  `json:"object"`
			Data   []model `json:"data"`
		}{Object: "list", Data: []model{}}
		for _, m := range cat.Models {
			if st.Has(m) {
				resp.Data = append(resp.Data, model{ID: m.ID, Object: "model", OwnedBy: "vramgate"})
			}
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
