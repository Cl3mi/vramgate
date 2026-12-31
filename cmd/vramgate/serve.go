package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/adapter/docling"
	"github.com/Cl3mi/vramgate/internal/adapter/llamacpp"
	"github.com/Cl3mi/vramgate/internal/adapter/speaches"
	"github.com/Cl3mi/vramgate/internal/adapter/tei"
	"github.com/Cl3mi/vramgate/internal/adapter/vllm"
	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/backend/docker"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/pki"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/store"
	"github.com/Cl3mi/vramgate/internal/trace"
)

var instancePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)

type serveFlags struct {
	listen, dockerHost, network string
	statePath, instance         string
	gpu                         string
	gpuIndex                    int
	budgetMiB, marginMiB        int
	maxUploadMiB                int
	maxDocumentMiB              int
	maxDocumentPages            int
	drainTimeout, reconcile     time.Duration
	runtimeGPU, prefetchImages  bool
	admin                       adminFlags
	mtls                        mtlsFlags
	otlp                        otlpFlags
}

func (f *serveFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.listen, "listen", "127.0.0.1:8090", "address of the OpenAI-compatible API")
	fs.StringVar(&f.dockerHost, "docker-host", envOr("DOCKER_HOST", "unix:///var/run/docker.sock"), "Docker Engine API (unix:// or tcp://)")
	fs.StringVar(&f.network, "runtime-network", "", "Docker network for runtimes; empty publishes runtime ports on 127.0.0.1 (development)")
	fs.StringVar(&f.statePath, "state", "/var/lib/vramgate/state.json", "state file (model modes, aliases, learned VRAM)")
	fs.StringVar(&f.instance, "instance", "default", "name of this vramgate; runtimes of other instances on the same Docker daemon are left alone")
	fs.StringVar(&f.gpu, "gpu", "nvidia-smi", `how to read GPU memory: "nvidia-smi" or "none" (needs --vram-budget-mib)`)
	fs.IntVar(&f.gpuIndex, "gpu-index", 0, "GPU to read with nvidia-smi")
	fs.IntVar(&f.budgetMiB, "vram-budget-mib", 0, "VRAM the scheduler may reserve; 0 means GPU total minus --vram-margin-mib")
	fs.IntVar(&f.marginMiB, "vram-margin-mib", 512, "VRAM kept free when the budget is derived from the GPU total")
	fs.IntVar(&f.maxUploadMiB, "max-upload-mib", 25, "size limit of audio uploads (/v1/audio/transcriptions); a transcription holds about twice the limit in memory while it is rewritten")
	fs.IntVar(&f.maxDocumentMiB, "max-document-mib", docling.DefaultMaxBytes>>20, "size limit of a document for OCR (/v1/ocr), before its base64 encoding; a request holds about three times the limit in memory while it is rewritten")
	fs.IntVar(&f.maxDocumentPages, "max-document-pages", docling.DefaultMaxPages, "page limit of a document for OCR (/v1/ocr); a longer document is refused before it is converted")
	fs.DurationVar(&f.drainTimeout, "drain-timeout", 2*time.Minute, "how long an unload waits for in-flight requests")
	fs.DurationVar(&f.reconcile, "reconcile-interval", 10*time.Second, "how often runtimes are checked for crashes")
	fs.BoolVar(&f.runtimeGPU, "runtime-gpu", true, "give runtimes the GPU (CDI device nvidia.com/gpu=all); false only for tests with fake runtimes")
	fs.BoolVar(&f.prefetchImages, "prefetch-images", true, "pull the runtime images of all pulled models in the background at startup, so that no first request waits for an image pull")
	f.admin.register(fs)
	f.mtls.register(fs)
	f.otlp.register(fs)
}

// newGPU builds the GPU reader for --gpu nvidia-smi; tests replace it.
var newGPU = func(index int) gpu.GPU { return gpu.NvidiaSMI{Index: index} }

// validate rejects flag values that cannot work.
func (f *serveFlags) validate() error {
	switch {
	case f.drainTimeout <= 0:
		return fmt.Errorf("%w: --drain-timeout must be positive", errUsage)
	case f.reconcile <= 0:
		return fmt.Errorf("%w: --reconcile-interval must be positive", errUsage)
	case f.marginMiB < 0:
		return fmt.Errorf("%w: --vram-margin-mib must not be negative", errUsage)
	case f.gpuIndex < 0:
		return fmt.Errorf("%w: --gpu-index must not be negative", errUsage)
	case f.maxUploadMiB <= 0:
		return fmt.Errorf("%w: --max-upload-mib must be positive", errUsage)
	case f.maxDocumentMiB <= 0:
		return fmt.Errorf("%w: --max-document-mib must be positive", errUsage)
	case f.maxDocumentPages <= 0:
		return fmt.Errorf("%w: --max-document-pages must be positive", errUsage)
	}
	if err := f.mtls.validate(); err != nil {
		return err
	}
	return f.otlp.validate(f.mtls.mode)
}

// budget returns the VRAM budget and the GPU used to measure runtimes.
func (f *serveFlags) budget(ctx context.Context) (int, gpu.GPU, error) {
	var g gpu.GPU
	switch f.gpu {
	case "none":
		if f.budgetMiB <= 0 {
			return 0, nil, fmt.Errorf("%w: --gpu none needs --vram-budget-mib", errUsage)
		}
		return f.budgetMiB, nil, nil
	case "nvidia-smi":
		g = newGPU(f.gpuIndex)
	default:
		return 0, nil, fmt.Errorf("%w: unknown --gpu %q", errUsage, f.gpu)
	}
	total, err := g.TotalMiB(ctx)
	if err != nil {
		return 0, nil, err
	}
	budget := f.budgetMiB
	if budget <= 0 {
		budget = total - f.marginMiB
	}
	if budget <= 0 || budget > total {
		return 0, nil, fmt.Errorf("VRAM budget %d MiB is outside the GPU's %d MiB", budget, total)
	}
	return budget, g, nil
}

func cmdServe(ctx context.Context, stop func(), args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var sf storeFlags
	sf.register(fs)
	var f serveFlags
	f.register(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if err := f.validate(); err != nil {
		return err
	}
	if !instancePattern.MatchString(f.instance) {
		return fmt.Errorf("%w: --instance must match %s", errUsage, instancePattern)
	}
	cat, err := catalog.Load(sf.catalog)
	if err != nil {
		return err
	}
	dc, err := docker.NewClient(f.dockerHost)
	if err != nil {
		return err
	}
	storeDir, err := sf.storeDir()
	if err != nil {
		return err
	}
	budget, g, err := f.budget(ctx)
	if err != nil {
		return err
	}
	params, err := scheduler.NodeParams(ctx, g, budget)
	if err != nil {
		return err
	}
	adapters := f.adapters()
	if err := validateCatalog(cat, adapters, params); err != nil {
		return err
	}
	if err := checkGPU(ctx, g, cat, log); err != nil {
		return err
	}
	// The CA loads before anything binds: a wrong passphrase fails fast.
	mt, err := f.mtls.setup(f.statePath, storeDir, log)
	if err != nil {
		return err
	}
	// Bind first: a second instance on the same port must fail before it
	// touches the runtimes (and certificates) of the first.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", f.listen)
	if err != nil {
		return err
	}
	healthLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", f.mtls.healthListen)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("health listener: %w", err)
	}
	adminLn, err := admin.Listen(ctx, f.admin.socket)
	if err == nil {
		err = mt.start()
	}
	if err != nil {
		_ = ln.Close()
		_ = healthLn.Close()
		if adminLn != nil {
			_ = adminLn.Close()
		}
		return err
	}
	be := docker.New(dc, f.network)
	if !f.runtimeGPU {
		be = be.WithoutGPU()
	}
	met := newServeMetrics(cat)
	spans, err := f.otlp.exporter(mt, met, f.instance, log)
	if err != nil {
		_ = ln.Close()
		_ = healthLn.Close()
		_ = adminLn.Close()
		return err
	}
	var tracer *trace.Tracer
	if spans != nil {
		tracer = trace.New(spans)
		defer func() {
			// After the scheduler stopped: its last spans go out too.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := spans.Shutdown(ctx); err != nil {
				log.Warn("flushing spans", "err", err)
			}
		}()
	}
	mgr, err := scheduler.New(scheduler.Config{
		Catalog: cat, Store: store.New(storeDir), Backend: be, Adapters: adapters,
		GPU: g, BudgetMiB: budget, StatePath: f.statePath, Instance: f.instance,
		DrainTimeout: f.drainTimeout, ReconcileInterval: f.reconcile, Log: log, Observer: met,
		PrefetchImages: f.prefetchImages, Tracer: tracer,
	})
	if err == nil {
		err = mgr.Start(ctx)
	}
	if err != nil {
		_ = ln.Close()
		_ = healthLn.Close()
		_ = adminLn.Close()
		return err
	}
	issuerCtx, stopIssuer := context.WithCancel(context.Background())
	defer stopIssuer()
	go mt.run(issuerCtx)

	met.watch(mgr.Status, mt, gpuStatsOf(g), time.Now)
	api := proxy.New(mgr, log).WithUploadLimit(int64(f.maxUploadMiB) << 20).WithDocumentLimit(int64(f.maxDocumentMiB) << 20).WithObserver(met).WithTracer(tracer)
	models := modelsHandler(cat, store.New(storeDir), func() map[string]string { return mgr.Status().Aliases })
	srv := apiServer(f.listen, apiHandler(mt.mode, api, models, met.reg.Handler()))
	// With mTLS off, /metrics is on the loopback health listener instead.
	var healthMetrics http.Handler
	if mt.mode == pki.Off {
		healthMetrics = met.reg.Handler()
	}
	healthSrv := &http.Server{Handler: healthHandler(mt, healthMetrics), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
	adminSrv := admin.NewServer(mgr, mt, log)
	errc := make(chan error, 3)
	go func() { errc <- srv.Serve(mt.listener(ln, log)) }()
	go func() { errc <- adminSrv.Serve(adminLn) }()
	go func() { errc <- healthSrv.Serve(healthLn) }()
	log.Info("serving", "addr", ln.Addr().String(), "mtls", f.mtls.mode, "otlp_endpoint", f.otlp.endpoint, "health_addr", healthLn.Addr().String(),
		"admin_socket", f.admin.socket, "models", len(cat.Models), "vram_budget_mib", budget, "instance", f.instance)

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
	log.Info("shutting down; loaded runtimes keep running and are adopted at the next start")
	// No new admin commands while HTTP drains (an activate would start a load
	// that Close then cancels); requests queued behind a load fail fast
	// instead of holding the HTTP drain. Closing a listener twice only
	// returns an error, which is ignored.
	_ = adminLn.Close()
	mgr.Drain()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("http shutdown", "err", err)
	}
	cancel()
	// Admin calls such as a swap can take minutes; do not wait for them.
	_ = adminSrv.Close()
	_ = healthSrv.Close()
	// Separate budget: a slow HTTP drain must not starve the scheduler stop.
	closeCtx, cancelClose := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelClose()
	if err := mgr.Close(closeCtx); err != nil {
		return errors.Join(serveErr, err)
	}
	return serveErr
}

// apiServer is the HTTP server of the API listener. ConnContext hands each
// request the identity its mTLS handshake verified (authorize).
func apiServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ConnContext:       pki.ConnContext,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: responses stream for as long as the model generates;
		// per-model request timeouts bound them instead.
	}
}

// apiHandler is the API listener's handler. With mTLS it serves /metrics
// beside the data API, each path for its identity (authorize). With mTLS
// off it serves the data API and /healthz, and the metrics move to the
// loopback health listener.
func apiHandler(mode pki.Mode, api http.Handler, models http.HandlerFunc, metrics http.Handler) http.Handler {
	if mode == pki.Off {
		return newMux(api, models, nil, true)
	}
	return authorize(newMux(api, models, metrics, false), mode)
}

// newMux routes the API: every route of the proxy's table goes to api, and
// GET /metrics to metrics unless it is nil. The catch-all matches any
// method, so unknown paths and method mismatches get an OpenAI-format JSON
// error instead of the mux's plain-text 404/405. healthz keeps /healthz on
// the API listener (mTLS off only: with mTLS it would need a client
// certificate; the health listener serves it always).
func newMux(api http.Handler, models http.HandlerFunc, metrics http.Handler, healthz bool) http.Handler {
	mux := http.NewServeMux()
	for _, rt := range proxy.Routes {
		mux.Handle("POST "+rt.Path, api)
	}
	mux.HandleFunc("GET /v1/models", models)
	if metrics != nil {
		mux.Handle("GET "+metricsPath, metrics)
	}
	if healthz {
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		proxy.WriteError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	})
	return mux
}

// runtimeAdapters returns the adapter of every catalog runtime.
// adapters are the runtime adapters serve uses: docling with the document
// limits of the flags.
func (f *serveFlags) adapters() adapter.Registry {
	reg := runtimeAdapters()
	reg["docling"] = docling.Adapter{MaxPages: f.maxDocumentPages, MaxBytes: int64(f.maxDocumentMiB) << 20}
	return reg
}

func runtimeAdapters() adapter.Registry {
	return adapter.Registry{
		"llamacpp": llamacpp.Adapter{}, "tei": tei.Adapter{}, "speaches": speaches.Adapter{}, "vllm": vllm.Adapter{},
		"docling": docling.Adapter{},
	}
}

// validateCatalog dry-runs every model through its adapter so that settings
// the catalog accepts but the adapter rejects fail at startup, not on the
// first request. The dry run has no store entry, so missing store files
// (adapter.ErrIncompleteStore) are not an error here.
func validateCatalog(cat *catalog.Catalog, reg adapter.Registry, p adapter.Params) error {
	for _, m := range cat.Models {
		a, err := reg.For(m)
		if err != nil {
			return fmt.Errorf("model %s: %w", m.ID, err)
		}
		if _, err := a.ContainerSpec(m, "/validate", p); err != nil && !errors.Is(err, adapter.ErrIncompleteStore) {
			return fmt.Errorf("model %s: %w", m.ID, err)
		}
		if _, ok := a.(adapter.Sleeper); m.StandbyMiB > 0 && !ok {
			return fmt.Errorf("model %s: standby_mib is set, but runtime %s cannot sleep", m.ID, m.Runtime)
		}
	}
	return nil
}

// checkGPU logs the GPU and refuses a catalog with an entry whose compute
// range excludes it: its runtime would fail at its first load. Without a
// GPU reader (--gpu none) or a compute capability to read, there is
// nothing to check.
func checkGPU(ctx context.Context, g gpu.GPU, cat *catalog.Catalog, log *slog.Logger) error {
	d, ok := g.(gpu.Describer)
	if g == nil {
		return nil
	}
	var info gpu.Info
	var err error
	if ok {
		info, err = d.Info(ctx)
	}
	if !ok || err != nil {
		log.Warn("GPU not described; runtime images are not checked against it", "err", err)
		return nil
	}
	cc, err := catalog.ParseComputeCap(info.ComputeCap)
	if err != nil {
		log.Warn("GPU compute capability unknown; runtime images are not checked against it", "gpu", info.Name, "driver", info.Driver)
		return nil
	}
	log.Info("gpu", "name", info.Name, "compute", info.ComputeCap, "memory_mib", info.MemoryMiB, "driver", info.Driver)
	var bad []string
	for _, f := range catalog.CheckCompute(cat, cc) {
		if f.Level == catalog.LevelFail {
			bad = append(bad, f.Message)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the catalog does not fit this GPU (vramgate catalog check --host says more): %s", strings.Join(bad, "; "))
	}
	return nil
}

// modelsHandler answers GET /v1/models with the pulled models (and those
// whose weights are in their image) and the aliases that point at them.
func modelsHandler(cat *catalog.Catalog, st *store.Store, aliases func() map[string]string) http.HandlerFunc {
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
		created := map[string]int64{}
		for _, m := range cat.Models {
			if m.InImage() {
				created[m.ID] = 0
				resp.Data = append(resp.Data, model{ID: m.ID, Object: "model", Created: 0, OwnedBy: "vramgate"})
				continue
			}
			man, err := st.Manifest(m)
			if err != nil {
				continue
			}
			created[m.ID] = 0
			if !man.PulledAt.IsZero() {
				created[m.ID] = man.PulledAt.Unix()
			}
			resp.Data = append(resp.Data, model{ID: m.ID, Object: "model", Created: created[m.ID], OwnedBy: "vramgate"})
		}
		al := aliases()
		for _, a := range slices.Sorted(maps.Keys(al)) {
			if c, ok := created[al[a]]; ok {
				resp.Data = append(resp.Data, model{ID: a, Object: "model", Created: c, OwnedBy: "vramgate"})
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
