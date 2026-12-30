package integration

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/adapter/docling"
	"github.com/Cl3mi/vramgate/internal/adapter/speaches"
	"github.com/Cl3mi/vramgate/internal/adapter/tei"
	"github.com/Cl3mi/vramgate/internal/adapter/vllm"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/test/fakeruntime"
)

// memBackend runs each "container" as an in-process fakeruntime HTTP
// server. It outlives scheduler restarts, so adoption can be tested.
type memBackend struct {
	gpu *gpu.Fake

	mu      sync.Mutex
	next    int
	started int
	byID    map[string]*memContainer
}

type memContainer struct {
	inst backend.Instance
	srv  *httptest.Server
}

func newMemBackend(g *gpu.Fake) *memBackend {
	return &memBackend{gpu: g, byID: map[string]*memContainer{}}
}

func (b *memBackend) Pull(context.Context, string) error { return nil }

func (b *memBackend) Start(_ context.Context, spec backend.Spec) (backend.Instance, error) {
	cfg, err := fakeruntime.ParseEnv(spec.Env)
	if err != nil {
		return backend.Instance{}, err
	}
	cfg.Name = spec.Labels["vramgate.model"]
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.byID {
		if c.inst.Name == spec.Name {
			return backend.Instance{}, fmt.Errorf("name %s in use", spec.Name)
		}
	}
	b.next++
	b.started++
	srv := httptest.NewServer(fakeruntime.New(cfg))
	inst := backend.Instance{
		ID: fmt.Sprintf("mem%d", b.next), Name: spec.Name, Labels: maps.Clone(spec.Labels),
		Running: true, Endpoint: srv.URL, PID: 5000 + b.next,
	}
	b.gpu.SetProcess(inst.PID, cfg.VRAMMiB)
	b.byID[inst.ID] = &memContainer{inst: inst, srv: srv}
	return inst, nil
}

func stopServer(srv *httptest.Server) {
	srv.CloseClientConnections() // Close alone waits for open streams
	srv.Close()
}

func (b *memBackend) Remove(_ context.Context, id string, _ time.Duration) error {
	b.mu.Lock()
	c, ok := b.byID[id]
	delete(b.byID, id)
	b.mu.Unlock()
	if ok {
		b.gpu.SetProcess(c.inst.PID, 0)
		if c.inst.Running {
			stopServer(c.srv)
		}
	}
	return nil
}

// kill simulates a runtime crash: the server stops, the container stays.
func (b *memBackend) kill(model string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.byID {
		if c.inst.Labels["vramgate.model"] == model && c.inst.Running {
			c.inst.Running = false
			c.inst.Endpoint = ""
			b.gpu.SetProcess(c.inst.PID, 0)
			stopServer(c.srv)
		}
	}
}

func (b *memBackend) Inspect(_ context.Context, id string) (backend.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.byID[id]
	if !ok {
		return backend.Instance{}, backend.ErrNotFound
	}
	inst := c.inst
	inst.Labels = maps.Clone(inst.Labels)
	return inst, nil
}

func (b *memBackend) List(_ context.Context, labels map[string]string) ([]backend.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []backend.Instance
next:
	for _, c := range b.byID {
		for k, v := range labels {
			if c.inst.Labels[k] != v {
				continue next
			}
		}
		inst := c.inst
		inst.Labels = maps.Clone(inst.Labels)
		inst.PID = 0 // like Docker's list, which does not inspect
		out = append(out, inst)
	}
	return out, nil
}

func (b *memBackend) Logs(context.Context, string, int) (string, error) { return "", nil }

func (b *memBackend) startCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.started
}

func (b *memBackend) closeAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.byID {
		if c.inst.Running {
			stopServer(c.srv)
		}
	}
}

// fakeAdapter passes the catalog args (KEY=VALUE) to the fake as its
// environment and probes its /health.
type fakeAdapter struct{}

func (fakeAdapter) ContainerSpec(m catalog.Model, dir string, _ adapter.Params) (backend.Spec, error) {
	for _, a := range m.Args {
		if !strings.HasPrefix(a, "FAKE_") {
			return backend.Spec{}, fmt.Errorf("unexpected arg %q", a)
		}
	}
	return backend.Spec{Image: m.Image, Env: m.Args, Mounts: []backend.Mount{{Source: dir, Target: "/models", ReadOnly: true}}}, nil
}

func (fakeAdapter) Ready(ctx context.Context, hc *http.Client, endpoint string) bool {
	return adapter.HealthOK(ctx, hc, endpoint+"/health")
}

// fakeAdapters are the stack's runtimes: fake runtimes driven like the
// real ones, through the real adapters' sleep, wake and rewrite code.
var fakeAdapters = adapter.Registry{
	"fake": fakeAdapter{}, "fake-vllm": vllmFake{}, "fake-tei": teiFake{}, "fake-speaches": speachesFake{},
	"fake-docling": doclingFake{},
}

// vllmFake sleeps, wakes and names its model like vLLM: the fake serves
// vLLM's sleep-mode endpoints and, like --served-model-name, answers only to
// the model id.
type vllmFake struct{}

var _ adapter.Sleeper = vllmFake{}

func (vllmFake) ContainerSpec(m catalog.Model, dir string, p adapter.Params) (backend.Spec, error) {
	spec, err := fakeAdapter{}.ContainerSpec(m, dir, p)
	spec.Env = append(slices.Clip(spec.Env), "FAKE_SERVED_NAME="+m.ID)
	return spec, err
}

func (vllmFake) Ready(ctx context.Context, hc *http.Client, endpoint string) bool {
	return vllm.Adapter{}.Ready(ctx, hc, endpoint)
}

func (vllmFake) Asleep(ctx context.Context, hc *http.Client, endpoint string) bool {
	return vllm.Adapter{}.Asleep(ctx, hc, endpoint)
}

func (vllmFake) Sleep(ctx context.Context, hc *http.Client, endpoint string) error {
	return vllm.Adapter{}.Sleep(ctx, hc, endpoint)
}

func (vllmFake) Wake(ctx context.Context, hc *http.Client, endpoint string) error {
	return vllm.Adapter{}.Wake(ctx, hc, endpoint)
}

func (vllmFake) Rewrite(route string, m catalog.Model, r *http.Request, body []byte) (adapter.Upstream, error) {
	return vllm.Adapter{}.Rewrite(route, m, r, body)
}

// teiFake translates rerank requests like TEI's adapter; the fake serves
// TEI's /rerank.
type teiFake struct{ fakeAdapter }

func (teiFake) Rewrite(route string, m catalog.Model, r *http.Request, body []byte) (adapter.Upstream, error) {
	return tei.Adapter{}.Rewrite(route, m, r, body)
}

// speachesFake rewrites the transcription model field like speaches'
// adapter.
type speachesFake struct{ fakeAdapter }

func (speachesFake) Rewrite(route string, m catalog.Model, r *http.Request, body []byte) (adapter.Upstream, error) {
	return speaches.Adapter{}.Rewrite(route, m, r, body)
}

// doclingFake turns OCR requests into conversions and back like docling's
// adapter; the fake serves docling-serve's /v1/convert/file.
type doclingFake struct{ fakeAdapter }

func (doclingFake) Rewrite(route string, m catalog.Model, r *http.Request, body []byte) (adapter.Upstream, error) {
	return docling.Adapter{MaxBytes: 1 << 20}.Rewrite(route, m, r, body)
}
