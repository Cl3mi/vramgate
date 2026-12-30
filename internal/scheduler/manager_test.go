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
	"slices"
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
	rmBlock    chan struct{} // if set, Remove waits for it
	startErr   error
	dieOnStart bool     // containers stop right after Start
	meter      *opMeter // if set, Start and Remove are metered GPU operations
	pulled     []string
	pullBlock  chan struct{} // if set, Pull waits for it
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{containers: map[string]*backend.Instance{}}
}

func (b *fakeBackend) Pull(ctx context.Context, image string) error {
	b.mu.Lock()
	b.pulled = append(b.pulled, image)
	b.mu.Unlock()
	if b.pullBlock != nil {
		select {
		case <-b.pullBlock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (b *fakeBackend) pulls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.pulled)
}

func (b *fakeBackend) Start(ctx context.Context, spec backend.Spec) (backend.Instance, error) {
	if b.meter != nil {
		b.meter.op()
	}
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
	if b.meter != nil {
		b.meter.op()
	}
	if b.rmBlock != nil {
		<-b.rmBlock
	}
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
func (b *fakeBackend) add(inst backend.Instance) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.containers[inst.ID] = &inst
}

// drop deletes a container behind the manager's back.
func (b *fakeBackend) drop(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.containers, id)
}

func (b *fakeBackend) kill(id string) {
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

type fakeAdapter struct {
	notReady atomic.Bool
	mu       sync.Mutex
	params   adapter.Params // of the last ContainerSpec call
}

func (a *fakeAdapter) ContainerSpec(m catalog.Model, dir string, p adapter.Params) (backend.Spec, error) {
	a.mu.Lock()
	a.params = p
	a.mu.Unlock()
	return backend.Spec{Image: m.Image, Mounts: []backend.Mount{{Source: dir, Target: "/models", ReadOnly: true}}, Port: 8080}, nil
}

func (a *fakeAdapter) lastParams() adapter.Params {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.params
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
		DrainTimeout: 100 * time.Millisecond, ReconcileInterval: 20 * time.Millisecond,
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

func (h *harness) restart(t *testing.T) {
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

func status(mgr *Manager, id string) ModelStatus {
	for _, m := range mgr.Status().Models {
		if m.ID == id {
			return m
		}
	}
	return ModelStatus{}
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
			if tgt.Endpoint != "http://vramgate-test-a" || tgt.Timeout != time.Minute || tgt.Model.ID != "a" {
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
	if spec.Labels[LabelInstance] != "test" || spec.Labels[LabelModel] != "a" || spec.Labels[LabelRevision] != rev || spec.Labels[LabelSpec] != specHash(spec) {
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
	waitFor(t, "b queued", func() bool { return status(h.mgr, "b").Queued == 1 })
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

func TestEnsureWithCancelledContextReturnsEarly(t *testing.T) {
	h := newHarness(t, 4096)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.mgr.Ensure(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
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
		m.QueueTimeout = time.Second
	})
	h.be.block = make(chan struct{})
	defer close(h.be.block)
	errs := make(chan error, 5)
	post := func() { go func() { _, err := h.mgr.Ensure(context.Background(), "a"); errs <- err }() }
	for range 4 {
		post()
	}
	waitFor(t, "4 queued", func() bool { return status(h.mgr, "a").Queued == 4 })
	post()
	if err := <-errs; !errors.Is(err, proxy.ErrQueueFull) {
		t.Fatalf("fifth request: %v, want queue full", err)
	}
	for range 4 {
		if err := <-errs; !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("queued request: %v, want deadline exceeded", err)
		}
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

func TestDrainFailsWaitersWithoutUnloading(t *testing.T) {
	h := newHarness(t, 4096)
	ensure(t, h.mgr, "a").Release() // ready and idle
	h.be.block = make(chan struct{})
	errc := make(chan error, 1)
	go func() { _, err := h.mgr.Ensure(context.Background(), "b"); errc <- err }()
	waitFor(t, "b loading", func() bool { return phase(h.mgr, "b") == "loading" })
	h.mgr.Drain()
	select {
	case err := <-errc:
		if !errors.Is(err, proxy.ErrUnavailable) {
			t.Fatalf("waiting request: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting Ensure did not return after Drain")
	}
	if _, err := h.mgr.Ensure(context.Background(), "a"); !errors.Is(err, proxy.ErrUnavailable) {
		t.Fatalf("Ensure after Drain: %v", err)
	}
	if _, removed := h.be.counts(); removed != 0 {
		t.Fatalf("removed = %d after Drain, want 0", removed)
	}
	if run := h.be.running(); !slices.Contains(run, "a") {
		t.Fatalf("running after Drain = %v, want a kept", run)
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

func TestSwapRefusesLockedAlias(t *testing.T) {
	h := newHarness(t, 4096)
	h.cfg.Catalog.LockedAliases = []string{"chat"}
	ensure(t, h.mgr, "chat").Release()
	err := h.mgr.Swap(context.Background(), "chat", "a", "b")
	if err == nil || !strings.Contains(err.Error(), "alias chat is locked") {
		t.Fatalf("swap of a locked alias: %v", err)
	}
	if got := h.mgr.Status().Aliases["chat"]; got != "a" {
		t.Fatalf("chat -> %s after a refused swap, want a", got)
	}
}

func TestStateAliasOfLockedAliasIsIgnored(t *testing.T) {
	h := newHarness(t, 4096)
	if err := state.Save(h.state, state.File{Aliases: map[string]string{"chat": "b"}}); err != nil {
		t.Fatal(err)
	}
	h.cfg.Catalog.LockedAliases = []string{"chat"}
	var logs strings.Builder
	h.cfg.Log = slog.New(slog.NewTextHandler(&logs, nil))
	mgr, err := New(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := mgr.Status().Aliases["chat"]; got != "a" {
		t.Fatalf("chat -> %s, want the catalog default a", got)
	}
	if !strings.Contains(logs.String(), "the alias is locked") {
		t.Fatalf("no warning logged: %s", logs.String())
	}
}

func TestWithdrawAfterAdmissionReleases(t *testing.T) {
	h := newHarness(t, 4096)
	req := h.mgr.reqID()
	reply := make(chan result, 1)
	if !h.mgr.post(msg{ev: Request{Req: req, Name: "a"}, reply: reply}) {
		t.Fatal("manager is not running")
	}
	waitFor(t, "request admitted", func() bool { return status(h.mgr, "a").InFlight == 1 })
	h.mgr.withdraw(req, reply)
	waitFor(t, "admission released", func() bool { return status(h.mgr, "a").InFlight == 0 })
}

func TestDrainTimeoutRemovesModelWithUnreleasedTarget(t *testing.T) {
	h := newHarness(t, 4096)
	tgt := ensure(t, h.mgr, "a") // never released before the drain timeout
	if err := h.mgr.Deactivate(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a removed after the drain timeout", func() bool { return len(h.be.running()) == 0 })
	tgt.Release()
}

func TestCloseDuringLoadKeepsIdleRuntimes(t *testing.T) {
	h := newHarness(t, 2500, func(m *catalog.Model) {
		if m.ID == "c" {
			m.VRAMEstimateMiB = 2000
		}
	})
	c, _ := h.cat.Get("c")
	if err := os.MkdirAll(h.cfg.Store.Dir(c), 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(store.Manifest{ModelID: c.ID, Repo: c.Source.Repo, Revision: rev})
	if err := os.WriteFile(filepath.Join(h.cfg.Store.Dir(c), "manifest.json"), data, 0o644); err != nil { //nolint:gosec // G306: test fixture
		t.Fatal(err)
	}
	ensure(t, h.mgr, "a").Release() // ready and idle
	h.be.block = make(chan struct{})
	errs := make(chan error, 2)
	for _, id := range []string{"b", "c"} {
		go func() { _, err := h.mgr.Ensure(context.Background(), id); errs <- err }()
		want := map[string]func() bool{
			"b": func() bool { return phase(h.mgr, "b") == "loading" },
			"c": func() bool { return status(h.mgr, "c").Queued == 1 },
		}[id]
		waitFor(t, id+" loading or queued", want)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.mgr.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for range 2 {
		err := <-errs
		t.Logf("request during close: %v", err)
	}
	if run := h.be.running(); len(run) != 1 || run[0] != "a" {
		t.Fatalf("running after close = %v, want [a]", run)
	}
}

func TestSaveDoesNotFreezeCatalogAliasDefaults(t *testing.T) {
	h := newHarness(t, 4096)
	// Any save persists the state; the unchanged default must not be frozen.
	if err := h.mgr.Activate(context.Background(), "b", state.OnDemand); err != nil {
		t.Fatal(err)
	}
	if f, _ := state.Load(h.state); len(f.Aliases) != 0 {
		t.Fatalf("saved aliases = %v, want none", f.Aliases)
	}
	h.cat.Aliases["chat"] = "b"
	h.restart(t)
	if got := h.mgr.Status().Aliases["chat"]; got != "b" {
		t.Fatalf("chat -> %s, want the new catalog default b", got)
	}
}

func TestSwappedAliasSurvivesRestartAndSwapBackDropsIt(t *testing.T) {
	h := newHarness(t, 4096)
	if err := h.mgr.Swap(context.Background(), "chat", "a", "b"); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	if got := h.mgr.Status().Aliases["chat"]; got != "b" {
		t.Fatalf("chat -> %s after restart, want b", got)
	}
	if err := h.mgr.Swap(context.Background(), "chat", "b", "a"); err != nil {
		t.Fatal(err)
	}
	if f, _ := state.Load(h.state); len(f.Aliases) != 0 {
		t.Fatalf("saved aliases = %v after swapping back to the default", f.Aliases)
	}
}

func TestStateOfUnknownModelsSurvivesSave(t *testing.T) {
	h := newHarness(t, 4096)
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	seed := state.File{
		Modes:      map[string]state.Mode{"gone": state.Disabled},
		Aliases:    map[string]string{"old": "gone"},
		LearnedMiB: map[string]int{state.LearnedKey("gone", rev): 700},
	}
	if err := state.Save(h.state, seed); err != nil {
		t.Fatal(err)
	}
	h.start(t)
	if err := h.mgr.Activate(context.Background(), "b", state.Pinned); err != nil { // saves
		t.Fatal(err)
	}
	f, _ := state.Load(h.state)
	if f.Modes["gone"] != state.Disabled || f.Aliases["old"] != "gone" || f.LearnedMiB[state.LearnedKey("gone", rev)] != 700 {
		t.Fatalf("state of the unknown model was lost: %+v", f)
	}
	// The model returns to the catalog: still disabled.
	h.cat.Models = append(h.cat.Models, catalog.Model{
		ID: "gone", Runtime: "fake", Image: "img@sha256:x", VRAMEstimateMiB: 1000,
		Source:      catalog.Source{Repo: "org/gone", Revision: rev},
		LoadTimeout: time.Second, RequestTimeout: time.Minute, MaxQueue: 4, QueueTimeout: time.Second,
	})
	h.restart(t)
	if got := status(h.mgr, "gone").Mode; got != state.Disabled {
		t.Fatalf("mode = %q after returning to the catalog, want disabled", got)
	}
}

func TestAdaptersGetTheGPUTotal(t *testing.T) {
	h := newHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if p := h.ad.lastParams(); p.TotalMiB != 6144 {
		t.Fatalf("Params = %+v, want TotalMiB 6144 (the GPU total)", p)
	}
	h.cfg.GPU = nil // --gpu none: the budget stands in for the total
	h.restart(t)
	ensure(t, h.mgr, "b").Release()
	if p := h.ad.lastParams(); p.TotalMiB != 4096 {
		t.Fatalf("Params = %+v, want TotalMiB 4096 (the budget)", p)
	}
}

// rewritingAdapter is a fakeAdapter that also rewrites requests.
type rewritingAdapter struct{ *fakeAdapter }

func (rewritingAdapter) Rewrite(string, catalog.Model, *http.Request, []byte) (adapter.Upstream, error) {
	return adapter.Upstream{Path: "/x"}, nil
}

func TestLookupAndTarget(t *testing.T) {
	h := newHarness(t, 4096)
	if m, err := h.mgr.Lookup("chat"); err != nil || m.ID != "a" {
		t.Fatalf("Lookup(chat) = %+v, %v; want model a", m, err)
	}
	if _, err := h.mgr.Lookup("zzz"); !errors.Is(err, proxy.ErrUnknownModel) {
		t.Fatalf("Lookup(zzz) err = %v, want ErrUnknownModel", err)
	}
	ensure(t, h.mgr, "chat").Release()
	if h.mgr.RewriterFor(catalog.Model{ID: "a", Runtime: "fake"}) != nil {
		t.Fatal("RewriterFor has a rewriter, although the adapter does not rewrite")
	}
	h.cfg.Adapters = adapter.Registry{"fake": rewritingAdapter{h.ad}}
	h.restart(t)
	if h.mgr.RewriterFor(catalog.Model{ID: "a", Runtime: "fake"}) == nil {
		t.Fatal("RewriterFor has no rewriter, although the adapter rewrites")
	}
}

func TestNodeParams(t *testing.T) {
	p, err := NodeParams(context.Background(), gpu.NewFake(6144), 4096)
	if err != nil || p.TotalMiB != 6144 || !p.TotalMeasured {
		t.Fatalf("NodeParams = %+v, %v; want the measured GPU total", p, err)
	}
	p, err = NodeParams(context.Background(), nil, 4096)
	if err != nil || p.TotalMiB != 4096 || p.TotalMeasured {
		t.Fatalf("NodeParams without GPU = %+v, %v; want the budget, not measured", p, err)
	}
}

func TestPrefetchImages(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		h := newHarness(t, 4000)
		time.Sleep(50 * time.Millisecond)
		if got := h.be.pulls(); len(got) != 0 {
			t.Fatalf("pulled %v without PrefetchImages", got)
		}
	})
	t.Run("pulled models, each image once", func(t *testing.T) {
		h := newHarness(t, 4000)
		if err := h.mgr.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		h.cat.Models[0].Image = "img-a@sha256:a"
		h.cat.Models[1].Image = "img-b@sha256:b"
		h.cat.Models[2].Image = "img-c@sha256:c" // c is not pulled
		b2 := h.cat.Models[1]
		b2.ID, b2.Image = "b2", "img-a@sha256:a" // a's image again
		h.cat.Models = append(h.cat.Models, b2)
		if err := os.MkdirAll(h.cfg.Store.Dir(b2), 0o755); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(store.Manifest{ModelID: b2.ID, Repo: b2.Source.Repo, Revision: rev})
		if err := os.WriteFile(filepath.Join(h.cfg.Store.Dir(b2), "manifest.json"), data, 0o644); err != nil { //nolint:gosec // G306: test fixture
			t.Fatal(err)
		}
		if !h.cfg.Store.Has(b2) {
			t.Fatal("b2 is not pulled")
		}
		h.cfg.PrefetchImages = true
		h.start(t)
		want := []string{"img-a@sha256:a", "img-b@sha256:b"}
		waitFor(t, "prefetch", func() bool { return len(h.be.pulls()) >= len(want) })
		time.Sleep(50 * time.Millisecond)
		if got := h.be.pulls(); !slices.Equal(got, want) {
			t.Fatalf("pulled %v, want %v", got, want)
		}
		if started, _ := h.be.counts(); started != 0 {
			t.Fatalf("prefetch started %d runtimes", started)
		}
	})
	t.Run("close cancels it", func(t *testing.T) {
		h := newHarness(t, 4000)
		h.be.pullBlock = make(chan struct{})
		h.cfg.PrefetchImages = true
		h.restart(t)
		waitFor(t, "a pull", func() bool { return len(h.be.pulls()) == 1 })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := h.mgr.Close(ctx); err != nil {
			t.Fatalf("Close during a prefetch: %v", err)
		}
	})
}

// TestImageOnlyModel: a model whose weights are in its image loads without
// a store entry, its runtime is labeled with the image's digest as the
// revision, and it is adopted after a restart.
func TestImageOnlyModel(t *testing.T) {
	h := newHarness(t, 4096)
	digest := "sha256:" + strings.Repeat("d", 64)
	c := &h.cat.Models[2] // not in the store
	c.Runtime, c.Source, c.Image = "docling", catalog.Source{}, "img@"+digest
	h.cfg.Adapters["docling"] = h.ad
	h.restart(t)
	ensure(t, h.mgr, "c").Release()
	insts, err := h.be.List(context.Background(), map[string]string{LabelModel: "c"})
	if err != nil || len(insts) != 1 {
		t.Fatalf("runtimes of c: %v, %v", insts, err)
	}
	if got := insts[0].Labels[LabelRevision]; got != digest {
		t.Fatalf("revision label %q, want %q", got, digest)
	}
	h.restart(t)
	waitFor(t, "c adopted", func() bool { return phase(h.mgr, "c") == "ready" })
	if started, removed := h.be.counts(); started != 1 || removed != 0 {
		t.Fatalf("started %d removed %d; want the runtime adopted, not restarted", started, removed)
	}
}
