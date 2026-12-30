package main

import (
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/health"
	"github.com/Cl3mi/vramgate/internal/metrics"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
)

// Histogram buckets, in seconds. A request, and the first byte of a
// stream, may wait for a cold load of several minutes.
var (
	requestBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}
	ttftBuckets    = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}
	loadBuckets    = []float64{1, 2.5, 5, 10, 20, 30, 60, 120, 300, 600}
	// A ready model admits at once; a cold load waits minutes.
	waitBuckets = []float64{0.01, 0.05, 0.1, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}
)

const mib = 1 << 20

// GPU figures are read at most every gpuStatsTTL, each read bounded by
// gpuStatsTimeout: a scrape must not wait for a wedged nvidia-smi.
const (
	gpuStatsTTL     = 5 * time.Second
	gpuStatsTimeout = 2 * time.Second
)

// serveMetrics are serve's metrics (design §9). They count as the proxy's
// and the scheduler's Observer; the gauges are read at scrape time. Every
// model label is a catalog id, so the series stay bounded.
type serveMetrics struct {
	reg                          *metrics.Registry
	requests, restarts           *metrics.Counter
	duration, ttft, loads, swaps *metrics.Histogram
	admissions, exits, evictions *metrics.Counter
	wait                         *metrics.Histogram
	dropped, exportFailures      *metrics.Counter
	pages                        *metrics.Counter
}

var (
	_ proxy.Observer     = (*serveMetrics)(nil)
	_ proxy.PageObserver = (*serveMetrics)(nil)
	_ scheduler.Observer = (*serveMetrics)(nil)
)

func newServeMetrics(cat *catalog.Catalog) *serveMetrics {
	reg := metrics.NewRegistry()
	m := &serveMetrics{
		reg: reg,
		requests: reg.Counter("vramgate_requests_total",
			`Requests to the model endpoints, by model (the catalog id; "" when the request names no catalog model), HTTP status (499: the client went away before an answer; "invalid": outside 100-599) `+
				`and reason (the OpenAI error code vramgate answered, upstream_error for an error status of the runtime, "" otherwise).`,
			"model", "code", "reason"),
		duration: reg.Histogram("vramgate_request_duration_seconds",
			"Time to answer a model request in full (queueing, loading and a streamed response included), by model.", requestBuckets, "model"),
		ttft: reg.Histogram("vramgate_ttft_seconds",
			"Time from the arrival of a streamed request (queueing and loading included) to the first byte of its event stream, by model.", ttftBuckets, "model"),
		loads: reg.Histogram("vramgate_model_load_seconds",
			"Time from the start of a model's runtime until it answers, by model.", loadBuckets, "model"),
		swaps: reg.Histogram("vramgate_swap_seconds",
			"Time from a swap command until the alias points at the ready target, by alias (finished swaps only).", loadBuckets, "alias"),
		restarts: reg.Counter("vramgate_runtime_restarts_total",
			"Runtimes lost while their model was loaded (crashed, stopped or failed to wake), by model; the model is loaded again.", "model"),
		admissions: reg.Counter("vramgate_admissions_total",
			"Requests for a pulled model that reached the scheduler, by model and the phase it was in on arrival (ready: served at once; idle: a cold load; sleeping: a wake; loading, waking: joined one under way).",
			"model", "phase"),
		wait: reg.Histogram("vramgate_queue_wait_seconds",
			"Time from a request's arrival at the scheduler until it was admitted to a ready runtime (loads and wakes it waited for included), by model; requests that were not admitted are not observed.",
			waitBuckets, "model"),
		exits: reg.Counter("vramgate_model_exits_total",
			"Models unloaded (action unload) or put to sleep (action sleep), by reason: evicted (to make room), disabled, swap, standby (operator), sleep_failed, startup (a runtime not adopted at start). Crashes are in vramgate_runtime_restarts_total.",
			"model", "action", "reason"),
		evictions: reg.Counter("vramgate_evictions_total",
			"Evictions (unloads and sleeps), by the model evicted and the model whose load or wake needed the room (by).",
			"model", "by"),
		pages: reg.Counter("vramgate_document_pages_total",
			"Pages of documents converted by successful OCR requests (/v1/ocr), by model.", "model"),
		dropped: reg.Counter("vramgate_trace_spans_dropped_total",
			"Spans lost before they reached the OTLP endpoint: the export queue was full, an export failed, or the shutdown budget ran out."),
		exportFailures: reg.Counter("vramgate_trace_export_failures_total",
			"Failed exports to the OTLP endpoint (each loses one batch of spans)."),
	}
	reg.GaugeFunc("vramgate_build_info", "1, labelled with the vramgate version and the Go version it was built with.", []string{"version", "goversion"},
		func(set func(float64, ...string)) { set(1, version, runtime.Version()) })
	m.dropped.Add(0)
	m.exportFailures.Add(0)
	// From 0, so that the first restart is an increase.
	for _, mod := range cat.Models {
		m.restarts.Add(0, mod.ID)
		if mod.Modality == catalog.ModalityDocument {
			m.pages.Add(0, mod.ID)
		}
	}
	return m
}

// Request implements proxy.Observer. Requests without a model count, but
// have no latency. A status outside the HTTP range (net/http passes on any
// upstream status from 100 to 999) counts as code "invalid". The reason is
// one of the proxy's fixed error codes, so the series stay bounded.
func (m *serveMetrics) Request(model string, status int, reason string, d time.Duration) {
	code := "invalid"
	if status >= 100 && status <= 599 {
		code = strconv.Itoa(status)
	}
	m.requests.Inc(model, code, reason)
	if model != "" {
		m.duration.Observe(d.Seconds(), model)
	}
}

// Pages implements proxy.PageObserver.
func (m *serveMetrics) Pages(model string, n int) { m.pages.Add(float64(n), model) }

// FirstByte implements proxy.Observer.
func (m *serveMetrics) FirstByte(model string, d time.Duration) { m.ttft.Observe(d.Seconds(), model) }

// Loaded implements scheduler.Observer.
func (m *serveMetrics) Loaded(model string, d time.Duration) { m.loads.Observe(d.Seconds(), model) }

// Swapped implements scheduler.Observer.
func (m *serveMetrics) Swapped(alias string, d time.Duration) { m.swaps.Observe(d.Seconds(), alias) }

// RuntimeLost implements scheduler.Observer.
func (m *serveMetrics) RuntimeLost(model string) { m.restarts.Inc(model) }

// Arrived implements scheduler.Observer.
func (m *serveMetrics) Arrived(model, phase string) { m.admissions.Inc(model, phase) }

// Admitted implements scheduler.Observer.
func (m *serveMetrics) Admitted(model string, wait time.Duration) {
	m.wait.Observe(wait.Seconds(), model)
}

// Exited implements scheduler.Observer.
func (m *serveMetrics) Exited(model, action, reason, by string) {
	m.exits.Inc(model, action, reason)
	if by != "" {
		m.evictions.Inc(model, by)
	}
}

// spansDropped and exportFailed count for the trace exporter.
func (m *serveMetrics) spansDropped(n int) { m.dropped.Add(float64(n)) }
func (m *serveMetrics) exportFailed()      { m.exportFailures.Inc() }

// watch registers the gauges: the scheduler's models and VRAM from status,
// health and certificate expiry from h, and the GPU from gpuStats (nil
// without a GPU reader; a failed read reports no GPU figures).
func (m *serveMetrics) watch(status func() scheduler.Snapshot, h admin.HealthSource, gpuStats func() (gpu.Stats, error), now func() time.Time) {
	m.reg.GaugeFunc("vramgate_model_state", "1 for the phase each model is in, 0 for the other phases.", []string{"model", "state"},
		func(set func(float64, ...string)) {
			for _, mod := range status().Models {
				for _, p := range scheduler.PhaseNames() {
					set(boolValue(mod.Phase == p), mod.ID, p)
				}
			}
		})
	m.reg.GaugeFunc("vramgate_model_mode", "1 for the mode each model is in (pinned, on-demand, disabled), 0 for the others.", []string{"model", "mode"},
		func(set func(float64, ...string)) {
			for _, mod := range status().Models {
				for _, mode := range []state.Mode{state.Pinned, state.OnDemand, state.Disabled} {
					set(boolValue(mod.Mode == mode), mod.ID, string(mode))
				}
			}
		})
	m.reg.GaugeFunc("vramgate_queue_depth", "Requests waiting for each model to load or wake.", []string{"model"},
		func(set func(float64, ...string)) {
			for _, mod := range status().Models {
				set(float64(mod.Queued), mod.ID)
			}
		})
	m.reg.GaugeFunc("vramgate_vram_bytes",
		`VRAM by kind: budget (what the scheduler may reserve), reserved (per model, and the total with model=""), `+
			`used (the last measurement of each ready or draining model's runtime, and their total with model="").`,
		[]string{"kind", "model"}, func(set func(float64, ...string)) {
			s := status()
			set(float64(s.BudgetMiB)*mib, "budget", "")
			reserved, used := 0, 0
			for _, mod := range s.Models {
				reserved += mod.ReservedMiB
				set(float64(mod.ReservedMiB)*mib, "reserved", mod.ID)
				if mod.Phase == scheduler.Ready.String() || mod.Phase == scheduler.Draining.String() {
					used += mod.LearnedMiB
					set(float64(mod.LearnedMiB)*mib, "used", mod.ID)
				}
			}
			set(float64(reserved)*mib, "reserved", "")
			set(float64(used)*mib, "used", "")
		})

	rep := &healthMemo{src: h, now: now}
	m.reg.GaugeFunc("vramgate_cert_expiry_seconds",
		"Seconds until a certificate expires (negative once it has), by service: the leaves the orchestrator issues, its own (vramgate) and the intermediate CA (intermediate-ca).",
		[]string{"service"}, func(set func(float64, ...string)) {
			for _, c := range rep.get().Certificates {
				if !c.NotAfter.IsZero() {
					set(c.NotAfter.Sub(now()).Seconds(), c.Name)
				}
			}
		})
	m.reg.GaugeFunc("vramgate_cert_warning_seconds",
		"Seconds left at which a certificate turns health degraded, by service: 48 h for the leaves (a quarter of their lifetime when that is shorter than the renewal margin), 30 days for the intermediate CA. The alert rules compare vramgate_cert_expiry_seconds with it.",
		[]string{"service"}, func(set func(float64, ...string)) {
			for _, c := range rep.get().Certificates {
				if !c.NotAfter.IsZero() && c.Warning > 0 {
					set(c.Warning.Seconds(), c.Name)
				}
			}
		})
	m.reg.GaugeFunc("vramgate_health_status", "1 for the orchestrator's aggregate health (ok, degraded or failing), 0 for the others.", []string{"status"},
		func(set func(float64, ...string)) {
			r := rep.get()
			for _, s := range []health.Status{health.OK, health.Degraded, health.Failing} {
				set(boolValue(r.Level() == s), string(s))
			}
		})

	if gpuStats == nil {
		return
	}
	gauge := func(name, help string, value func(gpu.Stats) (float64, bool)) {
		m.reg.GaugeFunc(name, help, nil, func(set func(float64, ...string)) {
			if s, err := gpuStats(); err == nil {
				if v, ok := value(s); ok {
					set(v)
				}
			}
		})
	}
	gauge("vramgate_gpu_utilization_ratio", "GPU utilisation over nvidia-smi's last sample period, from 0 to 1.",
		func(s gpu.Stats) (float64, bool) { return s.UtilizationPercent.Value / 100, s.UtilizationPercent.OK })
	gauge("vramgate_gpu_temperature_celsius", "GPU core temperature.",
		func(s gpu.Stats) (float64, bool) { return s.TemperatureC.Value, s.TemperatureC.OK })
	gauge("vramgate_gpu_power_watts", "GPU power draw.",
		func(s gpu.Stats) (float64, bool) { return s.PowerW.Value, s.PowerW.OK })
	m.reg.GaugeFunc("vramgate_gpu_memory_bytes", "GPU memory as nvidia-smi reports it (every process on the GPU), by kind: used, total.", []string{"kind"},
		func(set func(float64, ...string)) {
			s, err := gpuStats()
			if err != nil {
				return
			}
			for _, r := range []struct {
				kind string
				gpu.Reading
			}{{"used", s.MemoryUsedMiB}, {"total", s.MemoryTotalMiB}} {
				if r.OK {
					set(r.Value*mib, r.kind)
				}
			}
		})
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// healthMemo keeps a health report for a second: a scrape reads it for two
// families, and the report walks the data directory for root keys.
type healthMemo struct {
	src admin.HealthSource
	now func() time.Time
	mu  sync.Mutex
	at  time.Time
	r   health.Report
}

func (h *healthMemo) get() health.Report {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := h.now(); h.at.IsZero() || t.Sub(h.at) >= time.Second || t.Before(h.at) {
		h.r, h.at = h.src.Health(), t
	}
	return h.r
}

// gpuStatsOf returns a cached reader of g's figures, or nil if g cannot
// report them (no GPU reader, --gpu none).
func gpuStatsOf(g gpu.GPU) func() (gpu.Stats, error) {
	r, ok := g.(gpu.StatsReader)
	if !ok {
		return nil
	}
	c := &gpu.StatsCache{Reader: r, TTL: gpuStatsTTL, Timeout: gpuStatsTimeout}
	return c.Get
}
