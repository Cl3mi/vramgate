package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/state"
)

// countingGPU counts the measurements of a fake GPU.
type countingGPU struct {
	*gpu.Fake
	measured atomic.Int32
}

func (g *countingGPU) ProcessMiB(ctx context.Context, pid int) (int, error) {
	g.measured.Add(1)
	return g.Fake.ProcessMiB(ctx, pid)
}

// finish is the proxy's report of the status a request got.
func finish(tgt proxy.Target, status int) {
	if tgt.Answered != nil {
		tgt.Answered(status)
	}
	tgt.Release()
}

func learned(mgr *Manager, id string) int { return status(mgr, id).LearnedMiB }

func savedLearned(t *testing.T, h *harness, id string) int {
	t.Helper()
	f, err := state.Load(h.state)
	if err != nil {
		t.Fatal(err)
	}
	return f.LearnedMiB[state.LearnedKey(id, rev)]
}

// settle stops the manager once the loop has handled every message posted
// before the call (a round trip through it) and every background task,
// measurements included, has finished (Close waits for them): what has not
// been measured by then never is.
func settle(t *testing.T, mgr *Manager) {
	t.Helper()
	if err := mgr.Standby(context.Background(), "zzz"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("round trip: %v", err)
	}
	if err := mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestLazyRuntimeIsMeasuredAfterItsFirstAnswer: speaches loads its model
// on the first request, so at load its runtime holds next to no VRAM. A
// model measured below a tenth of its estimate is measured again after
// its first successful request, once per load (decision 13 of the M6
// plan).
func TestLazyRuntimeIsMeasuredAfterItsFirstAnswer(t *testing.T) {
	h := newHarness(t, 4096) // estimates 1000 MiB
	g := &countingGPU{Fake: h.gpu}
	h.cfg.GPU = g
	h.restart(t)
	ctx := context.Background()

	tgt := ensure(t, h.mgr, "a") // container c1, pid 1001: nothing on the GPU yet
	if got := learned(h.mgr, "a"); got != 0 || g.measured.Load() != 1 {
		t.Fatalf("after the load: learned %d, %d measurements", got, g.measured.Load())
	}
	h.gpu.SetProcess(1001, 1300)
	finish(tgt, 500) // a failed request is no sign the model is in VRAM
	// A measurement it started would be handled before the next request,
	// which then would not report its answer: once per load.
	tgt = ensure(t, h.mgr, "a")
	if tgt.Answered == nil {
		t.Fatal("measured after a failed request")
	}
	h.gpu.SetProcess(1001, 60)
	finish(tgt, 200)
	waitFor(t, "a measured again", func() bool { return learned(h.mgr, "a") == 60 })
	// Still below a tenth, but measured once for this load already.
	if tgt := ensure(t, h.mgr, "a"); tgt.Answered != nil {
		t.Fatal("a second measurement in one load")
	} else {
		tgt.Release()
	}

	// The next load (c2, pid 1002) is measured again after its first answer.
	if err := h.mgr.Deactivate(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a unloaded", func() bool { return phase(h.mgr, "a") == "idle" })
	if err := h.mgr.Activate(ctx, "a", state.OnDemand); err != nil {
		t.Fatal(err)
	}
	tgt = ensure(t, h.mgr, "a")
	h.gpu.SetProcess(1002, 1300)
	finish(tgt, 200)
	waitFor(t, "the new load measured", func() bool { return learned(h.mgr, "a") == 1300 })
	if got := savedLearned(t, h, "a"); got != 1300 {
		t.Fatalf("saved learned VRAM %d, want 1300", got)
	}
	if st := status(h.mgr, "a"); st.NeedMiB != 1300 {
		t.Fatalf("need %d MiB, want the measurement", st.NeedMiB)
	}
	settle(t, h.mgr)
	if n := g.measured.Load(); n != 4 {
		t.Fatalf("%d measurements, want 4: two loads, each measured again once", n)
	}
}

// flakyGPU fails one measurement, the failAt-th.
type flakyGPU struct {
	*gpu.Fake
	calls  atomic.Int32
	failAt int32
}

func (g *flakyGPU) ProcessMiB(ctx context.Context, pid int) (int, error) {
	if g.calls.Add(1) == g.failAt {
		return 0, errors.New("nvidia-smi: timed out")
	}
	return g.Fake.ProcessMiB(ctx, pid)
}

// TestFailedRemeasurementIsRetried: a measurement after the first answer
// that fails (nvidia-smi timed out) does not count as the load's one
// measurement: a later answer measures again.
func TestFailedRemeasurementIsRetried(t *testing.T) {
	h := newHarness(t, 4096) // estimates 1000 MiB
	g := &flakyGPU{Fake: h.gpu, failAt: 2}
	h.cfg.GPU = g
	h.restart(t)

	tgt := ensure(t, h.mgr, "a") // measured at load (call 1): nothing yet
	h.gpu.SetProcess(1001, 1300)
	finish(tgt, 200) // measured again (call 2): fails
	waitFor(t, "a request that reports its answer again", func() bool {
		tgt = ensure(t, h.mgr, "a")
		if tgt.Answered != nil {
			return true
		}
		tgt.Release()
		return false
	})
	finish(tgt, 200) // call 3
	waitFor(t, "a measured after the failed measurement", func() bool { return learned(h.mgr, "a") == 1300 })
	// Measured now: once per load again.
	if tgt := ensure(t, h.mgr, "a"); tgt.Answered != nil {
		t.Fatal("measured again after a successful measurement")
	} else {
		tgt.Release()
	}
	settle(t, h.mgr)
	if n := g.calls.Load(); n != 3 {
		t.Fatalf("%d measurements, want 3: the load, the failed one, its retry", n)
	}
}

// TestLazyRuntimeKeepsItsFigureAcrossLoads: the next load of a lazy
// runtime reads next to nothing again. That reading must not replace the
// figure measured after the first answer, or a load after a gateway
// restart (or a crash before the first answer) reserves only the estimate;
// the runtime is still measured again after its first answer.
func TestLazyRuntimeKeepsItsFigureAcrossLoads(t *testing.T) {
	h := newHarness(t, 4096) // estimates 1000 MiB
	ctx := context.Background()
	h.gpu.SetProcess(1001, 60)
	tgt := ensure(t, h.mgr, "a")
	h.gpu.SetProcess(1001, 1300)
	finish(tgt, 200)
	waitFor(t, "a measured after its first answer", func() bool { return learned(h.mgr, "a") == 1300 })

	if err := h.mgr.Deactivate(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a unloaded", func() bool { return phase(h.mgr, "a") == "idle" })
	if err := h.mgr.Activate(ctx, "a", state.OnDemand); err != nil {
		t.Fatal(err)
	}
	h.gpu.SetProcess(1002, 60) // the reload holds next to nothing again
	tgt = ensure(t, h.mgr, "a")
	if st := status(h.mgr, "a"); st.LearnedMiB != 1300 || st.ReservedMiB != 1300 || savedLearned(t, h, "a") != 1300 {
		t.Fatalf("after the reload: %+v, saved %d; want 1300 learned and reserved", st, savedLearned(t, h, "a"))
	}
	if tgt.Answered == nil {
		t.Fatal("the reload, lazy again, is not measured after its first answer")
	}
	tgt.Release() // no answer: the gateway restarts first

	h.restart(t) // adopts c2
	waitFor(t, "a adopted", func() bool { return phase(h.mgr, "a") == "ready" })
	if st := status(h.mgr, "a"); st.NeedMiB != 1300 || st.ReservedMiB != 1300 {
		t.Fatalf("after a restart: %+v, want 1300 MiB needed and reserved", st)
	}
	h.gpu.SetProcess(1002, 1400)
	if tgt := ensure(t, h.mgr, "a"); tgt.Answered != nil {
		t.Fatal("an adopted runtime with a plausible figure is measured again")
	} else {
		tgt.Release()
	}
}

func TestMeasuredRuntimeIsNotMeasuredAgain(t *testing.T) {
	h := newHarness(t, 4096)
	g := &countingGPU{Fake: h.gpu}
	h.cfg.GPU = g
	h.restart(t)
	h.gpu.SetProcess(1001, 100) // a tenth of the estimate: plausible
	tgt := ensure(t, h.mgr, "a")
	if tgt.Answered != nil {
		t.Fatal("a measured model asks for the status of its answers")
	}
	finish(tgt, 200)
	settle(t, h.mgr)
	if n := g.measured.Load(); n != 1 {
		t.Fatalf("%d measurements, want only the load's", n)
	}
}

// TestAnswerWhileUnloadingIsNotMeasured: the drain timeout unloads a model
// whose request is still in flight; that request's answer can arrive while
// the runtime is being removed. The runtime is not measured then.
func TestAnswerWhileUnloadingIsNotMeasured(t *testing.T) {
	h := newHarness(t, 4096)
	g := &countingGPU{Fake: h.gpu}
	h.cfg.GPU = g
	h.restart(t)
	tgt := ensure(t, h.mgr, "a") // lazy: nothing on the GPU at load
	unblock := make(chan struct{})
	h.be.rmBlock = unblock
	if err := h.mgr.Deactivate(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the drain timeout", func() bool { return phase(h.mgr, "a") == "unloading" })
	h.gpu.SetProcess(1001, 1300)
	tgt.Answered(200)
	// A round trip has the answer handled while a is still unloading:
	// Remove waits for unblock.
	if err := h.mgr.Standby(context.Background(), "zzz"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("round trip: %v", err)
	}
	close(unblock)
	waitFor(t, "a unloaded", func() bool { return phase(h.mgr, "a") == "idle" })
	tgt.Release()
	settle(t, h.mgr)
	if n := g.measured.Load(); n != 1 {
		t.Fatalf("%d measurements, want only the load's", n)
	}
}

// TestCoreMeasured: a measurement after a first answer counts only while
// the runtime it measured serves (ready or draining). One that arrives once
// the model is going to sleep, asleep, waking, or ready again after a wake
// or reload, is of a runtime that is gone or not the one serving: applying
// it would break "a waking model reserves NeedMiB" (§4.5, invariant 1).
func TestCoreMeasured(t *testing.T) {
	s := NewState(4096, []ModelConfig{{ID: "a", EstimateMiB: 1000, StandbyMiB: 100, MaxQueue: 2}}, nil)
	a := s.Models["a"]
	if acts := decide(s, Measured{Model: "a", MiB: 1300, Gen: a.readyGen}); len(acts) != 0 || a.LearnedMiB != 0 {
		t.Fatalf("a measurement of an idle model: %v, learned %d", acts, a.LearnedMiB)
	}
	load(t, s, "a", 1)
	gen := a.readyGen
	if acts := decide(s, Measured{Model: "a", MiB: 0, Gen: gen}); len(acts) != 0 || a.LearnedMiB != 0 {
		t.Fatalf("0 MiB is no measurement: %v", acts)
	}
	if acts := decide(s, Measured{Model: "nope", MiB: 5}); len(acts) != 0 {
		t.Fatalf("unknown model: %v", acts)
	}
	if acts := decide(s, Measured{Model: "a", MiB: 1300, Gen: gen - 1}); len(acts) != 0 || a.LearnedMiB != 0 {
		t.Fatalf("a measurement of an earlier runtime: %v, learned %d", acts, a.LearnedMiB)
	}
	acts := decide(s, Measured{Model: "a", MiB: 1300, Gen: gen})
	if len(acts) != 1 || acts[0] != (Save{}) || a.LearnedMiB != 1300 || a.NeedMiB() != 1300 || a.ReservedMiB != 1000 {
		t.Fatalf("measured: %v, learned %d, reserved %d", acts, a.LearnedMiB, a.ReservedMiB)
	}
	if acts := decide(s, Measured{Model: "a", MiB: 1300, Gen: gen}); len(acts) != 0 {
		t.Fatalf("an unchanged figure is saved again: %v", acts)
	}

	sleep(t, s, "a", 2)
	if acts := decide(s, Measured{Model: "a", MiB: 1400, Gen: gen}); len(acts) != 0 || a.LearnedMiB != 1300 {
		t.Fatalf("a measurement of a sleeping model: %v, learned %d", acts, a.LearnedMiB)
	}
	if acts := decide(s, Request{Req: 3, Name: "a"}); !has(acts, Wake{Model: "a"}) {
		t.Fatalf("request: %v, want Wake", acts)
	}
	if acts := decide(s, Measured{Model: "a", MiB: 1400, Gen: gen}); len(acts) != 0 || a.ReservedMiB != a.NeedMiB() {
		t.Fatalf("a measurement while waking: %v, reserved %d, needs %d", acts, a.ReservedMiB, a.NeedMiB())
	}
	decide(s, Woken{Model: "a"})
	if acts := decide(s, Measured{Model: "a", MiB: 1400, Gen: gen}); len(acts) != 0 || a.LearnedMiB != 1300 {
		t.Fatalf("a measurement from before the sleep: %v, learned %d", acts, a.LearnedMiB)
	}
	if a.readyGen == gen {
		t.Fatal("a wake leaves the ready generation")
	}
	decide(s, SetMode{Req: 4, Model: "a", Mode: state.Disabled}) // request 3 in flight: drains
	if acts := decide(s, Measured{Model: "a", MiB: 1400, Gen: a.readyGen}); a.Phase != Draining || !has(acts, Save{}) || a.LearnedMiB != 1400 {
		t.Fatalf("a measurement while draining: %v, %v, learned %d", acts, a.Phase, a.LearnedMiB)
	}
}

// TestCoreLazyReadingKeepsLearnedFigure: a runtime that loads its weights
// on the first request (speaches) holds next to nothing at load. That
// reading must not replace the figure measured after an earlier first
// answer, or a load after a restart, or after a crash before the first
// answer, reserves only the estimate.
func TestCoreLazyReadingKeepsLearnedFigure(t *testing.T) {
	s := NewState(4096, []ModelConfig{{ID: "a", EstimateMiB: 1000, LearnedMiB: 1300, MaxQueue: 2}}, nil)
	a := s.Models["a"]
	decide(s, Request{Req: 1, Name: "a"})
	if acts := decide(s, Loaded{Model: "a", MeasuredMiB: 60}); has(acts, Save{}) || a.LearnedMiB != 1300 || !a.lazy {
		t.Fatalf("a lazy reading at load: %v, learned %d, lazy %v", acts, a.LearnedMiB, a.lazy)
	}
	if acts := decide(s, Measured{Model: "a", MiB: 60, Gen: a.readyGen}); len(acts) != 0 || a.LearnedMiB != 1300 {
		t.Fatalf("a lazy reading after the first answer: %v, learned %d", acts, a.LearnedMiB)
	}
	decide(s, Done{Model: "a"})
	decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
	decide(s, Unloaded{Model: "a"})
	decide(s, SetMode{Req: 3, Model: "a", Mode: state.OnDemand})
	decide(s, Request{Req: 4, Name: "a"})
	if a.Phase != Loading || a.ReservedMiB != 1300 {
		t.Fatalf("reload: %v with %d MiB reserved, want the learned 1300", a.Phase, a.ReservedMiB)
	}
	// A plausible reading (a tenth of the estimate or more) replaces it.
	if acts := decide(s, Loaded{Model: "a", MeasuredMiB: 100}); !has(acts, Save{}) || a.LearnedMiB != 100 || a.lazy {
		t.Fatalf("a plausible reading: %v, learned %d, lazy %v", acts, a.LearnedMiB, a.lazy)
	}

	// Without a plausible figure, a lazy reading is kept; the runtime is
	// lazy at this load either way.
	s = NewState(4096, []ModelConfig{{ID: "b", EstimateMiB: 1000, MaxQueue: 2}}, nil)
	b := s.Models["b"]
	decide(s, Request{Req: 1, Name: "b"})
	if acts := decide(s, Loaded{Model: "b", MeasuredMiB: 60}); !has(acts, Save{}) || b.LearnedMiB != 60 || !b.lazy {
		t.Fatalf("a first lazy reading: %v, learned %d, lazy %v", acts, b.LearnedMiB, b.lazy)
	}
	if acts := decide(s, Measured{Model: "b", MiB: 1300, Gen: b.readyGen}); !has(acts, Save{}) || b.LearnedMiB != 1300 {
		t.Fatalf("after the first answer: %v, learned %d", acts, b.LearnedMiB)
	}
}

// TestCoreAdoptedRuntimeIsLazyWithoutAPlausibleFigure: an adopted runtime
// is not measured; it is measured after its first answer unless a
// plausible figure is learned.
func TestCoreAdoptedRuntimeIsLazyWithoutAPlausibleFigure(t *testing.T) {
	s := NewState(4096, []ModelConfig{{ID: "a", EstimateMiB: 1000, LearnedMiB: 60}, {ID: "b", EstimateMiB: 1000, LearnedMiB: 1300}}, nil)
	decide(s, Adopt{Model: "a"})
	decide(s, Adopt{Model: "b"})
	if a, b := s.Models["a"], s.Models["b"]; !a.lazy || b.lazy || a.readyGen == 0 || b.readyGen == 0 {
		t.Fatalf("adopted: a lazy %v gen %d, b lazy %v gen %d", a.lazy, a.readyGen, b.lazy, b.readyGen)
	}
}
