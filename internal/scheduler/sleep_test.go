package scheduler

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/state"
)

// opMeter records how many GPU operations run at once. Each operation takes
// a few milliseconds, so overlapping ones are caught.
type opMeter struct {
	mu          sync.Mutex
	active, max int
}

func (o *opMeter) op() {
	o.mu.Lock()
	o.active++
	o.max = max(o.max, o.active)
	o.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	o.mu.Lock()
	o.active--
	o.mu.Unlock()
}

func (o *opMeter) peak() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.max
}

// sleepyAdapter is a fakeAdapter whose runtime can sleep.
type sleepyAdapter struct {
	*fakeAdapter
	meter             *opMeter
	asleep            sync.Map // endpoint -> true
	sleeps, wakes     atomic.Int32
	sleepErr, wakeErr atomic.Bool
}

var _ adapter.Sleeper = (*sleepyAdapter)(nil)

// Ready is false while the runtime at endpoint is asleep, as with vLLM.
func (a *sleepyAdapter) Ready(ctx context.Context, hc *http.Client, endpoint string) bool {
	_, asleep := a.asleep.Load(endpoint)
	return !asleep && a.fakeAdapter.Ready(ctx, hc, endpoint)
}

// Asleep is true while the runtime at endpoint is asleep and healthy.
func (a *sleepyAdapter) Asleep(ctx context.Context, hc *http.Client, endpoint string) bool {
	_, asleep := a.asleep.Load(endpoint)
	return asleep && a.fakeAdapter.Ready(ctx, hc, endpoint)
}

func (a *sleepyAdapter) Sleep(_ context.Context, _ *http.Client, endpoint string) error {
	a.meter.op()
	a.sleeps.Add(1)
	if a.sleepErr.Load() {
		return errors.New("sleep failed")
	}
	a.asleep.Store(endpoint, true)
	return nil
}

func (a *sleepyAdapter) Wake(_ context.Context, _ *http.Client, endpoint string) error {
	a.meter.op()
	a.wakes.Add(1)
	a.asleep.Delete(endpoint) // awake, or about to be removed
	if a.wakeErr.Load() {
		return errors.New("wake failed")
	}
	return nil
}

// newSleepHarness is newHarness with models that can sleep (standby 100 MiB)
// and a meter on every GPU operation of the backend and the adapter.
func newSleepHarness(t *testing.T, budget int) (*harness, *sleepyAdapter) {
	t.Helper()
	h := newHarness(t, budget, func(m *catalog.Model) { m.StandbyMiB = 100 })
	ad := &sleepyAdapter{fakeAdapter: h.ad, meter: &opMeter{}}
	h.be.meter = ad.meter
	h.cfg.Adapters = adapter.Registry{"fake": ad}
	h.restart(t)
	return h, ad
}

func TestStandbyAndWake(t *testing.T) {
	h, ad := newSleepHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatalf("Standby: %v", err)
	}
	if st := status(h.mgr, "a"); st.Phase != "sleeping" || st.ReservedMiB != 100 || st.StandbyMiB != 100 || ad.sleeps.Load() != 1 {
		t.Fatalf("after standby: %+v, %d sleeps", st, ad.sleeps.Load())
	}
	tgt := ensure(t, h.mgr, "a") // wakes a
	tgt.Release()
	if tgt.Endpoint != "http://vramgate-test-a" || phase(h.mgr, "a") != "ready" || ad.wakes.Load() != 1 {
		t.Fatalf("after request: target %+v, phase %s, %d wakes", tgt, phase(h.mgr, "a"), ad.wakes.Load())
	}
	if started, removed := h.be.counts(); started != 1 || removed != 0 {
		t.Fatalf("started %d removed %d, want 1 and 0: a woke, not reloaded", started, removed)
	}
}

func TestStandbyErrors(t *testing.T) {
	h := newHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); !errors.Is(err, ErrNoStandby) {
		t.Fatalf("Standby without a Sleeper: %v, want ErrNoStandby", err)
	}
	if err := h.mgr.Standby(context.Background(), "zzz"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("Standby of an unknown model: %v, want ErrUnknown", err)
	}
	h2, _ := newSleepHarness(t, 4096)
	if err := h2.mgr.Standby(context.Background(), "a"); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("Standby of an idle model: %v, want ErrNotLoaded", err)
	}
}

func TestEvictionPutsModelToSleep(t *testing.T) {
	h, ad := newSleepHarness(t, 1200)
	ensure(t, h.mgr, "a").Release()
	ensure(t, h.mgr, "b").Release()
	if phase(h.mgr, "a") != "sleeping" || ad.sleeps.Load() != 1 {
		t.Fatalf("a %s after loading b, %d sleeps; want sleeping", phase(h.mgr, "a"), ad.sleeps.Load())
	}
	ensure(t, h.mgr, "a").Release()
	if phase(h.mgr, "b") != "sleeping" || phase(h.mgr, "a") != "ready" {
		t.Fatalf("a %s, b %s; want a ready and b sleeping", phase(h.mgr, "a"), phase(h.mgr, "b"))
	}
	if started, removed := h.be.counts(); started != 2 || removed != 0 {
		t.Fatalf("started %d removed %d, want 2 and 0", started, removed)
	}
}

func TestManagerFailedSleepUnloads(t *testing.T) {
	h, ad := newSleepHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	ad.sleepErr.Store(true)
	if err := h.mgr.Standby(context.Background(), "a"); !errors.Is(err, ErrSleepFailed) {
		t.Fatalf("Standby: %v, want ErrSleepFailed", err)
	}
	waitFor(t, "a unloaded", func() bool { return phase(h.mgr, "a") == "idle" })
	if run := h.be.running(); len(run) != 0 {
		t.Fatalf("running = %v, want none", run)
	}
}

func TestManagerFailedWakeRemovesRuntime(t *testing.T) {
	h, ad := newSleepHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	ad.wakeErr.Store(true)
	if _, err := h.mgr.Ensure(context.Background(), "a"); !errors.Is(err, proxy.ErrUnavailable) || !errors.Is(err, ErrFailed) {
		t.Fatalf("Ensure: %v, want a failed model", err)
	}
	if st := status(h.mgr, "a"); st.Phase != "idle" || st.ReservedMiB != 0 || len(h.be.running()) != 0 {
		t.Fatalf("after a failed wake: %+v, running %v", st, h.be.running())
	}
	ad.wakeErr.Store(false)
	ensure(t, h.mgr, "a").Release() // a fresh load
	if started, _ := h.be.counts(); started != 2 {
		t.Fatalf("started %d, want a reload", started)
	}
}

func TestSleepingRuntimeThatVanishesIsACrash(t *testing.T) {
	h, _ := newSleepHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	insts, _ := h.be.List(context.Background(), map[string]string{LabelModel: "a"})
	if len(insts) != 1 {
		t.Fatalf("runtimes of a: %v", insts)
	}
	h.be.drop(insts[0].ID)
	waitFor(t, "crash detected", func() bool { return phase(h.mgr, "a") == "idle" })
}

func TestGPUOperationsNeverOverlap(t *testing.T) {
	h, ad := newSleepHarness(t, 4096)
	ctx := context.Background()
	parallel := func(fs ...func() error) {
		t.Helper()
		errs := make(chan error, len(fs))
		for _, f := range fs {
			go func() { errs <- f() }()
		}
		for range fs {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
	}
	use := func(id string) func() error {
		return func() error {
			tgt, err := h.mgr.Ensure(ctx, id)
			if err == nil {
				tgt.Release()
			}
			return err
		}
	}
	parallel(use("a"), use("b"))                                 // two loads
	parallel(func() error { return h.mgr.Deactivate(ctx, "a") }, // an unload and a sleep
		func() error { return h.mgr.Standby(ctx, "b") })
	waitFor(t, "a unloaded", func() bool { return phase(h.mgr, "a") == "idle" })
	parallel(func() error { return h.mgr.Activate(ctx, "a", state.OnDemand) })
	parallel(use("a"), use("b")) // a load and a wake
	if ad.sleeps.Load() != 1 || ad.wakes.Load() != 1 {
		t.Fatalf("%d sleeps and %d wakes, want 1 and 1", ad.sleeps.Load(), ad.wakes.Load())
	}
	if n := ad.meter.peak(); n != 1 {
		t.Fatalf("%d GPU operations ran at once, want 1", n)
	}
}

// A wake still waiting for the GPU slot when Close cancels it never ran: the
// runtime is still there, asleep, so its record is kept.
func TestWakeAbortedByCloseKeepsRuntime(t *testing.T) {
	h, ad := newSleepHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatalf("Standby: %v", err)
	}
	h.mgr.gpu <- struct{}{} // another GPU operation holds the slot
	go func() { _, _ = h.mgr.Ensure(context.Background(), "a") }()
	waitFor(t, "a waking", func() bool { return phase(h.mgr, "a") == "waking" })
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, ok := h.mgr.insts["a"]; !ok || ad.wakes.Load() != 0 {
		t.Fatalf("after Close: record kept %v, %d wakes; want the record and no wake", ok, ad.wakes.Load())
	}
}

func TestRestartAdoptsSleepingRuntime(t *testing.T) {
	h, ad := newSleepHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatalf("Standby: %v", err)
	}
	h.restart(t)
	waitFor(t, "a adopted", func() bool { return phase(h.mgr, "a") == "sleeping" })
	if st := status(h.mgr, "a"); st.ReservedMiB != 100 {
		t.Fatalf("a adopted asleep: %+v, want its 100 MiB standby reserved", st)
	}
	tgt := ensure(t, h.mgr, "a") // wakes a
	tgt.Release()
	if tgt.Endpoint != "http://vramgate-test-a" || ad.wakes.Load() != 1 {
		t.Fatalf("after request: target %+v, %d wakes", tgt, ad.wakes.Load())
	}
	if started, removed := h.be.counts(); started != 1 || removed != 0 {
		t.Fatalf("started %d removed %d, want 1 and 0: a woke after the restart, not reloaded", started, removed)
	}
}

func TestRestartRemovesSleepingRuntimeWithoutStandby(t *testing.T) {
	h, _ := newSleepHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatalf("Standby: %v", err)
	}
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The catalog no longer gives a standby_mib; the spec is unchanged
	// (the fake adapter ignores it), so the standby check refuses it.
	h.cat.Models[0].StandbyMiB = 0
	h.start(t)
	if st := status(h.mgr, "a"); st.Phase != "idle" || st.ReservedMiB != 0 {
		t.Fatalf("a after restart: %+v, want idle", st)
	}
	if _, removed := h.be.counts(); removed != 1 {
		t.Fatalf("removed %d, want the sleeping runtime removed", removed)
	}
}
