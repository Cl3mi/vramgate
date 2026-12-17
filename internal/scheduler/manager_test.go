package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/state"
	"github.com/Cl3mi/vramgate/internal/store"
)

// fakeBackend keeps containers in memory.
type fakeBackend struct {
	mu         sync.Mutex
	containers map[string]*backend.Instance
	started    []backend.Spec
	removed    []string
	next       int
	block      chan struct{} // if set, Start waits for it
	startErr   error
	dieOnStart bool // containers stop right after Start
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{containers: map[string]*backend.Instance{}}
}

func (b *fakeBackend) Pull(context.Context, string) error { return nil }

func (b *fakeBackend) Start(ctx context.Context, spec backend.Spec) (backend.Instance, error) {
	if b.block != nil {
		select {
		case <-b.block:
		case <-ctx.Done():
			return backend.Instance{}, ctx.Err()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.startErr != nil {
		return backend.Instance{}, b.startErr
	}
	b.next++
	b.started = append(b.started, spec)
	inst := &backend.Instance{
		ID: fmt.Sprintf("c%d", b.next), Name: spec.Name, Labels: spec.Labels,
		Running: !b.dieOnStart, Endpoint: "http://" + spec.Name, PID: 1000 + b.next,
	}
	b.containers[inst.ID] = inst
	return *inst, nil
}

func (b *fakeBackend) Remove(_ context.Context, id string, _ time.Duration) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.removed = append(b.removed, id)
	delete(b.containers, id)
	return nil
}

func (b *fakeBackend) Inspect(_ context.Context, id string) (backend.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	inst, ok := b.containers[id]
	if !ok {
		return backend.Instance{}, backend.ErrNotFound
	}
	return *inst, nil
}

func (b *fakeBackend) List(_ context.Context, labels map[string]string) ([]backend.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []backend.Instance
outer:
	for _, inst := range b.containers {
		for k, v := range labels {
			if inst.Labels[k] != v {
				continue outer
			}
		}
		out = append(out, *inst)
	}
	return out, nil
}

func (b *fakeBackend) Logs(context.Context, string, int) (string, error) { return "log line", nil }

// add puts a container in place, as if left by a previous run.
func (b *fakeBackend) add(inst backend.Instance) { //nolint:unused // used by the reconcile tests (Task 9)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.containers[inst.ID] = &inst
}

func (b *fakeBackend) kill(id string) { //nolint:unused // used by the reconcile tests (Task 9)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.containers[id].Running = false
}

func (b *fakeBackend) counts() (started, removed int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.started), len(b.removed)
}

func (b *fakeBackend) running() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for _, inst := range b.containers {
		if inst.Running {
			ids = append(ids, inst.Labels[LabelModel])
		}
	}
	return ids
}

type fakeAdapter struct{ notReady atomic.Bool }

func (a *fakeAdapter) ContainerSpec(m catalog.Model, dir string) (backend.Spec, error) {
	return backend.Spec{Image: m.Image, Mounts: []backend.Mount{{Source: dir, Target: "/models", ReadOnly: true}}, Port: 8080}, nil
}

func (a *fakeAdapter) Ready(context.Context, *http.Client, string) bool { return !a.notReady.Load() }

type harness struct {
	mgr   *Manager
	be    *fakeBackend
	ad    *fakeAdapter
	gpu   *gpu.Fake
	cat   *catalog.Catalog
	cfg   Config
	state string
}

const rev = "0123456789012345678901234567890123456789"

// newHarness builds a manager over models a, b, c (1000 MiB each, all
// pulled except c) with alias chat -> a. opts adjust every model.
func newHarness(t *testing.T, budget int, opts ...func(*catalog.Model)) *harness {
	t.Helper()
	cat := &catalog.Catalog{Version: 1, Aliases: map[string]string{"chat": "a"}}
	st := store.New(t.TempDir())
	for _, id := range []string{"a", "b", "c"} {
		m := catalog.Model{
			ID: id, Runtime: "fake", Image: "img@sha256:x", VRAMEstimateMiB: 1000,
			Source:      catalog.Source{Repo: "org/" + id, Revision: rev},
			LoadTimeout: time.Second, RequestTimeout: time.Minute, MaxQueue: 4, QueueTimeout: 3 * time.Second,
		}
		for _, o := range opts {
			o(&m)
		}
		cat.Models = append(cat.Models, m)
		if id == "c" {
			continue
		}
		if err := os.MkdirAll(st.Dir(m), 0o755); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(store.Manifest{ModelID: m.ID, Repo: m.Source.Repo, Revision: rev})
		if err := os.WriteFile(filepath.Join(st.Dir(m), "manifest.json"), data, 0o644); err != nil { //nolint:gosec // G306: test fixture
			t.Fatal(err)
		}
	}
	h := &harness{be: newFakeBackend(), ad: &fakeAdapter{}, gpu: gpu.NewFake(6144), cat: cat, state: filepath.Join(t.TempDir(), "state.json")}
	h.cfg = Config{
		Catalog: cat, Store: st, Backend: h.be, Adapters: adapter.Registry{"fake": h.ad}, GPU: h.gpu,
		BudgetMiB: budget, StatePath: h.state, Instance: "test",
		DrainTimeout: time.Second, ReconcileInterval: 20 * time.Millisecond,
	}
	h.start(t)
	return h
}

func (h *harness) start(t *testing.T) {
	t.Helper()
	mgr, err := New(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr.poll = 5 * time.Millisecond
	mgr.tick = 10 * time.Millisecond
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.mgr = mgr
	t.Cleanup(func() { _ = mgr.Close(context.Background()) })
}

func (h *harness) restart(t *testing.T) { //nolint:unused // used by the reconcile tests (Task 9)
	t.Helper()
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.start(t)
}

func ensure(t *testing.T, mgr *Manager, name string) proxy.Target {
	t.Helper()
	tgt, err := mgr.Ensure(context.Background(), name)
	if err != nil {
		t.Fatalf("Ensure(%s): %v", name, err)
	}
	return tgt
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func phase(mgr *Manager, id string) string {
	for _, m := range mgr.Status().Models {
		if m.ID == id {
			return m.Phase
		}
	}
	return ""
}

func TestEnsureRejectsUnknownAndUnpulled(t *testing.T) {
	h := newHarness(t, 4096)
	if _, err := h.mgr.Ensure(context.Background(), "nope"); !errors.Is(err, proxy.ErrUnknownModel) {
		t.Errorf("unknown: %v", err)
	}
	if _, err := h.mgr.Ensure(context.Background(), "c"); !errors.Is(err, proxy.ErrModelNotPulled) {
		t.Errorf("unpulled: %v", err)
	}
}

func TestEnsureLoadsOnceForConcurrentRequests(t *testing.T) {
	h := newHarness(t, 4096)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tgt, err := h.mgr.Ensure(context.Background(), "chat")
			if err != nil {
				t.Errorf("Ensure: %v", err)
				return
			}
			if tgt.Endpoint != "http://vramgate-test-a" || tgt.Timeout != time.Minute {
				t.Errorf("target = %+v", tgt)
			}
			tgt.Release()
		}()
	}
	wg.Wait()
	if started, _ := h.be.counts(); started != 1 {
		t.Fatalf("started %d runtimes, want 1", started)
	}
	spec := h.be.started[0]
	if spec.Labels[LabelInstance] != "test" || spec.Labels[LabelModel] != "a" || spec.Labels[LabelRevision] != rev {
		t.Fatalf("labels = %v", spec.Labels)
	}
}

func TestTwoModelsStayResidentWhenTheyFit(t *testing.T) {
	h := newHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	ensure(t, h.mgr, "b").Release()
	ensure(t, h.mgr, "a").Release()
	if started, removed := h.be.counts(); started != 2 || removed != 0 {
		t.Fatalf("started %d removed %d, want 2 and 0", started, removed)
	}
}

func TestBusyModelIsEvictedOnlyAfterRelease(t *testing.T) {
	h := newHarness(t, 1500)
	ta := ensure(t, h.mgr, "a")
	got := make(chan error, 1)
	go func() {
		tb, err := h.mgr.Ensure(context.Background(), "b")
		if err == nil {
			tb.Release()
		}
		got <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if _, removed := h.be.counts(); removed != 0 {
		t.Fatal("a was removed while a request was in flight")
	}
	ta.Release()
	if err := <-got; err != nil {
		t.Fatalf("Ensure(b): %v", err)
	}
	if run := h.be.running(); len(run) != 1 || run[0] != "b" {
		t.Fatalf("running = %v, want [b]", run)
	}
}

func TestCancelledRequestDoesNotTriggerLoad(t *testing.T) {
	h := newHarness(t, 4096)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.mgr.Ensure(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if started, _ := h.be.counts(); started != 0 {
		t.Fatalf("started %d runtimes for a cancelled request", started)
	}
}

func TestLoadContinuesWhenWaiterLeaves(t *testing.T) {
	h := newHarness(t, 4096)
	h.be.block = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := h.mgr.Ensure(ctx, "a"); done <- err }()
	waitFor(t, "load to start", func() bool { return phase(h.mgr, "a") == "loading" })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	close(h.be.block)
	waitFor(t, "a ready", func() bool { return phase(h.mgr, "a") == "ready" })
	if st := h.mgr.Status(); st.Models[0].InFlight != 0 {
		t.Fatalf("in flight = %d after the waiter left", st.Models[0].InFlight)
	}
}

func TestQueueFullAndQueueTimeout(t *testing.T) {
	h := newHarness(t, 4096, func(m *catalog.Model) {
		m.LoadTimeout = 5 * time.Second
		m.QueueTimeout = 200 * time.Millisecond
	})
	h.be.block = make(chan struct{})
	defer close(h.be.block)
	errs := make(chan error, 5)
	for range 5 {
		go func() { _, err := h.mgr.Ensure(context.Background(), "a"); errs <- err }()
	}
	var full, timeout int
	for range 5 {
		switch err := <-errs; {
		case errors.Is(err, proxy.ErrQueueFull):
			full++
		case errors.Is(err, context.DeadlineExceeded):
			timeout++
		default:
			t.Errorf("unexpected err %v", err)
		}
	}
	if full != 1 || timeout != 4 {
		t.Fatalf("queue full %d, timed out %d; want 1 and 4", full, timeout)
	}
}

func TestRuntimeThatNeverGetsReadyIsRemoved(t *testing.T) {
	h := newHarness(t, 4096)
	h.ad.notReady.Store(true)
	if _, err := h.mgr.Ensure(context.Background(), "a"); !errors.Is(err, proxy.ErrUnavailable) || !errors.Is(err, ErrFailed) {
		t.Fatalf("err = %v, want unavailable/failed", err)
	}
	if _, removed := h.be.counts(); removed != 1 {
		t.Fatalf("removed %d, want 1", removed)
	}
	h.ad.notReady.Store(false)
	ensure(t, h.mgr, "a").Release()
}

func TestRuntimeThatExitsFailsFast(t *testing.T) {
	h := newHarness(t, 4096)
	h.ad.notReady.Store(true)
	h.be.dieOnStart = true
	began := time.Now()
	if _, err := h.mgr.Ensure(context.Background(), "a"); !errors.Is(err, ErrFailed) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(began) > time.Second {
		t.Fatalf("took %v; waitReady should notice the exit", time.Since(began))
	}
}

func TestLearnedVRAMIsMeasuredAndSaved(t *testing.T) {
	h := newHarness(t, 4096)
	h.gpu.SetProcess(1001, 1300) // PID of the first container
	ensure(t, h.mgr, "a").Release()
	f, err := state.Load(h.state)
	if err != nil {
		t.Fatal(err)
	}
	if f.LearnedMiB[state.LearnedKey("a", rev)] != 1300 {
		t.Fatalf("learned = %v", f.LearnedMiB)
	}
	for _, m := range h.mgr.Status().Models {
		if m.ID == "a" && m.NeedMiB != 1300 {
			t.Fatalf("need = %d, want 1300", m.NeedMiB)
		}
	}
}

func TestActivatePinnedLoadsAndPersists(t *testing.T) {
	h := newHarness(t, 4096)
	if err := h.mgr.Activate(context.Background(), "b", state.Pinned); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if phase(h.mgr, "b") != "ready" {
		t.Fatalf("phase = %s", phase(h.mgr, "b"))
	}
	f, _ := state.Load(h.state)
	if f.Modes["b"] != state.Pinned {
		t.Fatalf("modes = %v", f.Modes)
	}
	if err := h.mgr.Activate(context.Background(), "c", state.Pinned); err == nil || !strings.Contains(err.Error(), "not pulled") {
		t.Fatalf("activate unpulled: %v", err)
	}
}

func TestDeactivateUnloads(t *testing.T) {
	h := newHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Deactivate(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a unloaded", func() bool { return len(h.be.running()) == 0 })
	if _, err := h.mgr.Ensure(context.Background(), "a"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("err = %v, want disabled", err)
	}
}

func TestSwapFlipsAlias(t *testing.T) {
	h := newHarness(t, 4096)
	ensure(t, h.mgr, "chat").Release()
	if err := h.mgr.Swap(context.Background(), "chat", "a", "b"); err != nil {
		t.Fatalf("Swap: %v", err)
	}
	if tgt := ensure(t, h.mgr, "chat"); tgt.Endpoint != "http://vramgate-test-b" {
		t.Fatalf("chat now served by %s", tgt.Endpoint)
	} else {
		tgt.Release()
	}
	waitFor(t, "a unloaded", func() bool { return phase(h.mgr, "a") == "idle" })
	f, _ := state.Load(h.state)
	if f.Aliases["chat"] != "b" {
		t.Fatalf("saved aliases = %v", f.Aliases)
	}
	if err := h.mgr.Swap(context.Background(), "chat", "b", "c"); err == nil || !strings.Contains(err.Error(), "not pulled") {
		t.Fatalf("swap to unpulled: %v", err)
	}
}

func TestCloseLeavesRuntimesRunning(t *testing.T) {
	h := newHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if run := h.be.running(); len(run) != 1 {
		t.Fatalf("running after close = %v", run)
	}
	if _, err := h.mgr.Ensure(context.Background(), "a"); !errors.Is(err, proxy.ErrUnavailable) {
		t.Fatalf("Ensure after Close: %v", err)
	}
}

func TestCloseAbortsLoadInProgress(t *testing.T) {
	h := newHarness(t, 4096)
	h.be.block = make(chan struct{})
	errc := make(chan error, 1)
	go func() { _, err := h.mgr.Ensure(context.Background(), "a"); errc <- err }()
	waitFor(t, "load to start", func() bool { return phase(h.mgr, "a") == "loading" })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.mgr.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-errc; !errors.Is(err, proxy.ErrUnavailable) {
		t.Fatalf("waiting request: %v", err)
	}
}

func modalities(m *catalog.Model) {
	if m.ID == "b" {
		m.Modality = catalog.ModalityEmbed
		return
	}
	m.Modality = catalog.ModalityChat
}

func TestSwapRejectsDifferentModality(t *testing.T) {
	h := newHarness(t, 4096, modalities)
	ensure(t, h.mgr, "chat").Release()
	err := h.mgr.Swap(context.Background(), "chat", "a", "b")
	if err == nil || !strings.Contains(err.Error(), "modalities") {
		t.Fatalf("swap across modalities: %v", err)
	}
	if got := h.mgr.Status().Aliases["chat"]; got != "a" {
		t.Fatalf("chat -> %s after a rejected swap, want a", got)
	}
	if phase(h.mgr, "b") != "idle" {
		t.Fatalf("b phase = %s after a rejected swap", phase(h.mgr, "b"))
	}
}

func TestStateAliasWithDifferentModalityIsIgnored(t *testing.T) {
	h := newHarness(t, 4096, modalities)
	if err := state.Save(h.state, state.File{Aliases: map[string]string{"chat": "b"}}); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	h.cfg.Log = slog.New(slog.NewTextHandler(&logs, nil))
	mgr, err := New(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := mgr.Status().Aliases["chat"]; got != "a" {
		t.Fatalf("chat -> %s, want the catalog default a", got)
	}
	if !strings.Contains(logs.String(), "modality differs") {
		t.Fatalf("no warning logged: %s", logs.String())
	}
}
