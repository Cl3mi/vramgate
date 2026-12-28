package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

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
	time.Sleep(50 * time.Millisecond)
	if n := g.measured.Load(); n != 1 {
		t.Fatalf("measured after a failed request (%d measurements)", n)
	}
	h.gpu.SetProcess(1001, 60)
	finish(ensure(t, h.mgr, "a"), 200)
	waitFor(t, "a measured again", func() bool { return learned(h.mgr, "a") == 60 })
	// Still below a tenth, but measured once for this load already.
	h.gpu.SetProcess(1001, 1300)
	finish(ensure(t, h.mgr, "a"), 204)
	time.Sleep(50 * time.Millisecond)
	if got, n := learned(h.mgr, "a"), g.measured.Load(); got != 60 || n != 2 {
		t.Fatalf("a second measurement in one load: learned %d, %d measurements", got, n)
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
	f, err := state.Load(h.state)
	if err != nil || f.LearnedMiB[state.LearnedKey("a", rev)] != 1300 {
		t.Fatalf("saved learned VRAM %v, %v; want 1300", f.LearnedMiB, err)
	}
	if st := status(h.mgr, "a"); st.NeedMiB != 1300 {
		t.Fatalf("need %d MiB, want the measurement", st.NeedMiB)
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
	time.Sleep(50 * time.Millisecond)
	if n := g.measured.Load(); n != 1 {
		t.Fatalf("%d measurements, want only the load's", n)
	}
}

func TestCoreMeasured(t *testing.T) {
	s := NewState(4096, []ModelConfig{{ID: "a", EstimateMiB: 1000}}, nil)
	if acts := Decide(s, t0, Measured{Model: "a", MiB: 0}); len(acts) != 0 || s.Models["a"].LearnedMiB != 0 {
		t.Fatalf("0 MiB is no measurement: %v", acts)
	}
	if acts := Decide(s, t0, Measured{Model: "nope", MiB: 5}); len(acts) != 0 {
		t.Fatalf("unknown model: %v", acts)
	}
	acts := Decide(s, t0, Measured{Model: "a", MiB: 1300})
	if len(acts) != 1 || acts[0] != (Save{}) || s.Models["a"].LearnedMiB != 1300 || s.Models["a"].NeedMiB() != 1300 {
		t.Fatalf("measured: %v, learned %d", acts, s.Models["a"].LearnedMiB)
	}
	if acts := Decide(s, t0, Measured{Model: "a", MiB: 1300}); len(acts) != 0 {
		t.Fatalf("an unchanged figure is saved again: %v", acts)
	}
}
