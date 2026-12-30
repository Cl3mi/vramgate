package main

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/health"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/scheduler"
)

func scrape(t *testing.T, m *serveMetrics) string {
	t.Helper()
	var b strings.Builder
	if _, err := m.reg.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestServeMetrics(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	cat := &catalog.Catalog{Models: []catalog.Model{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d", Modality: catalog.ModalityDocument}, {ID: "e", Modality: catalog.ModalityDocument}}}
	m := newServeMetrics(cat)
	rep := health.Report{Status: health.Degraded, Certificates: []health.Cert{
		{Name: "vramgate", NotAfter: now.Add(48 * time.Hour), Warning: 48 * time.Hour},
		{Name: "litellm", NotAfter: now.Add(-time.Minute), Warning: 48 * time.Hour},
		{Name: "caddy", Error: "never issued", Warning: 48 * time.Hour},
		{Name: "intermediate-ca", NotAfter: now.Add(24 * time.Hour), Warning: 30 * 24 * time.Hour},
	}}
	stats := gpu.Stats{
		UtilizationPercent: gpu.Reading{Value: 42, OK: true}, PowerW: gpu.Reading{Value: 41.5, OK: true},
		MemoryUsedMiB: gpu.Reading{Value: 1024, OK: true}, MemoryTotalMiB: gpu.Reading{Value: 6144, OK: true},
	}
	m.watch((&fakeController{}).Status, staticHealth(rep), func() (gpu.Stats, error) { return stats, nil }, func() time.Time { return now })

	var obs proxy.Observer = m
	obs.Request("a", 200, "", 1500*time.Millisecond)
	obs.Request("", 404, "model_not_found", time.Millisecond)
	obs.Request("a", 503, "model_unavailable", time.Millisecond)
	obs.FirstByte("a", 300*time.Millisecond)
	obs.(proxy.PageObserver).Pages("d", 2)
	obs.(proxy.PageObserver).Pages("d", 3)
	var sched scheduler.Observer = m
	sched.Loaded("a", 12*time.Second)
	sched.Swapped("chat", 30*time.Second)
	sched.RuntimeLost("b")
	sched.Arrived("a", "idle")
	sched.Arrived("a", "ready")
	sched.Arrived("a", "ready")
	sched.Admitted("a", 20*time.Second)
	sched.Admitted("a", 0)
	sched.Exited("b", "unload", scheduler.ReasonEvicted, "a")
	sched.Exited("c", "sleep", scheduler.ReasonStandby, "")
	m.spansDropped(3)
	m.exportFailed()

	got := scrape(t, m)
	for _, line := range []string{
		`vramgate_model_state{model="a",state="ready"} 1`,
		`vramgate_model_state{model="a",state="idle"} 0`,
		`vramgate_model_state{model="c",state="sleeping"} 1`,
		`vramgate_queue_depth{model="b"} 0`,
		`vramgate_vram_bytes{kind="budget",model=""} 5905580032`,
		`vramgate_vram_bytes{kind="reserved",model=""} 1388314624`, // 1024 + 300 MiB
		`vramgate_vram_bytes{kind="reserved",model="c"} 314572800`,
		`vramgate_vram_bytes{kind="used",model="a"} 943718400`, // learned 900 MiB of the ready model
		`vramgate_vram_bytes{kind="used",model=""} 943718400`,
		`vramgate_requests_total{model="a",code="200",reason=""} 1`,
		`vramgate_document_pages_total{model="d"} 5`,
		`vramgate_document_pages_total{model="e"} 0`, // there before the first page
		`vramgate_requests_total{model="",code="404",reason="model_not_found"} 1`,
		`vramgate_requests_total{model="a",code="503",reason="model_unavailable"} 1`,
		`vramgate_admissions_total{model="a",phase="idle"} 1`,
		`vramgate_admissions_total{model="a",phase="ready"} 2`,
		`vramgate_queue_wait_seconds_count{model="a"} 2`,
		`vramgate_queue_wait_seconds_bucket{model="a",le="0.01"} 1`,
		`vramgate_queue_wait_seconds_bucket{model="a",le="30"} 2`,
		`vramgate_model_exits_total{model="b",action="unload",reason="evicted"} 1`,
		`vramgate_model_exits_total{model="c",action="sleep",reason="standby"} 1`,
		`vramgate_evictions_total{model="b",by="a"} 1`,
		`vramgate_model_mode{model="a",mode="pinned"} 1`,
		`vramgate_model_mode{model="a",mode="on-demand"} 0`,
		`vramgate_model_mode{model="b",mode="on-demand"} 1`,
		`vramgate_model_mode{model="c",mode="disabled"} 0`,
		`vramgate_build_info{version="dev",goversion="` + runtime.Version() + `"} 1`,
		`vramgate_trace_spans_dropped_total 3`,
		`vramgate_trace_export_failures_total 1`,
		`vramgate_request_duration_seconds_count{model="a"} 2`,
		`vramgate_ttft_seconds_bucket{model="a",le="0.5"} 1`,
		`vramgate_model_load_seconds_sum{model="a"} 12`,
		`vramgate_swap_seconds_count{alias="chat"} 1`,
		`vramgate_runtime_restarts_total{model="a"} 0`, // there before the first restart
		`vramgate_runtime_restarts_total{model="b"} 1`,
		`vramgate_cert_expiry_seconds{service="vramgate"} 172800`,
		`vramgate_cert_expiry_seconds{service="litellm"} -60`,
		`vramgate_cert_expiry_seconds{service="intermediate-ca"} 86400`,
		`vramgate_cert_warning_seconds{service="vramgate"} 172800`,
		`vramgate_cert_warning_seconds{service="litellm"} 172800`,
		`vramgate_cert_warning_seconds{service="intermediate-ca"} 2592000`,
		`vramgate_health_status{status="degraded"} 1`,
		`vramgate_health_status{status="ok"} 0`,
		`vramgate_gpu_utilization_ratio 0.42`,
		`vramgate_gpu_power_watts 41.5`,
		`vramgate_gpu_memory_bytes{kind="used"} 1073741824`,
		`vramgate_gpu_memory_bytes{kind="total"} 6442450944`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing %s", line)
		}
	}
	for _, absent := range []string{
		`kind="used",model="b"`, `kind="used",model="c"`, // not awake: nothing measured to report
		`service="caddy"`,                                   // never issued
		`vramgate_gpu_temperature_celsius`,                  // [N/A]
		`vramgate_request_duration_seconds_count{model=""}`, // no model, no latency
		`vramgate_evictions_total{model="c"`,                // a standby is no eviction
	} {
		if strings.Contains(got, absent) {
			t.Errorf("unexpected %s", absent)
		}
	}
	if t.Failed() {
		t.Log(got)
	}
}

// TestRequestCodeIsAnHTTPStatus: net/http passes on any upstream status
// from 100 to 999; the code label keeps to the HTTP range, 100 to 599.
func TestRequestCodeIsAnHTTPStatus(t *testing.T) {
	m := newServeMetrics(&catalog.Catalog{})
	for _, status := range []int{100, 599, 600, 999, 99, 0, -1} {
		m.Request("a", status, "", time.Millisecond)
	}
	got := scrape(t, m)
	for _, line := range []string{
		`vramgate_requests_total{model="a",code="100",reason=""} 1`,
		`vramgate_requests_total{model="a",code="599",reason=""} 1`,
		`vramgate_requests_total{model="a",code="invalid",reason=""} 5`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing %s in\n%s", line, got)
		}
	}
	if strings.Contains(got, `code="600"`) || strings.Contains(got, `code="999"`) {
		t.Errorf("a status outside the HTTP range is a label value:\n%s", got)
	}
}

func TestServeMetricsWithoutGPUStats(t *testing.T) {
	for name, stats := range map[string]func() (gpu.Stats, error){
		"no GPU reader":    nil,
		"nvidia-smi fails": func() (gpu.Stats, error) { return gpu.Stats{}, errors.New("nvidia-smi: GPU lost") },
	} {
		m := newServeMetrics(&catalog.Catalog{})
		m.watch((&fakeController{}).Status, staticHealth(health.Report{}), stats, time.Now)
		got := scrape(t, m)
		if strings.Contains(got, "vramgate_gpu_") {
			t.Errorf("%s: GPU metrics reported:\n%s", name, got)
		}
		if !strings.Contains(got, "vramgate_trace_spans_dropped_total 0\n") || !strings.Contains(got, "vramgate_trace_export_failures_total 0\n") {
			t.Errorf("%s: trace counters not at 0 before the first drop:\n%s", name, got)
		}
		if !strings.Contains(got, `vramgate_health_status{status="ok"} 1`) {
			t.Errorf("%s: health missing:\n%s", name, got)
		}
	}
}
