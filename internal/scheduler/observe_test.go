package scheduler

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/state"
)

type fakeObserver struct {
	mu       sync.Mutex
	loads    []string
	swaps    []string
	lost     []string
	arrived  []string // model:phase
	admitted []string
	exits    []string // model:action:reason:by
}

func (o *fakeObserver) Arrived(model, phase string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.arrived = append(o.arrived, model+":"+phase)
}

func (o *fakeObserver) Admitted(model string, wait time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if wait < 0 {
		panic("negative queue wait")
	}
	o.admitted = append(o.admitted, model)
}

func (o *fakeObserver) Exited(model, action, reason, by string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.exits = append(o.exits, strings.Join([]string{model, action, reason, by}, ":"))
}

func (o *fakeObserver) requests() (arrived, admitted, exits []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.arrived), slices.Clone(o.admitted), slices.Clone(o.exits)
}

func (o *fakeObserver) Loaded(model string, d time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if d <= 0 {
		panic("non-positive load time")
	}
	o.loads = append(o.loads, model)
}

func (o *fakeObserver) Swapped(alias string, d time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if d <= 0 {
		panic("non-positive swap time")
	}
	o.swaps = append(o.swaps, alias)
}

func (o *fakeObserver) RuntimeLost(model string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lost = append(o.lost, model)
}

func (o *fakeObserver) seen() (loads, swaps, lost []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.loads), slices.Clone(o.swaps), slices.Clone(o.lost)
}

func TestObserverSeesLoadsSwapsAndLostRuntimes(t *testing.T) {
	h := newHarness(t, 4096)
	obs := &fakeObserver{}
	h.cfg.Observer = obs
	h.restart(t)
	ctx := context.Background()
	ensure(t, h.mgr, "chat").Release()
	if err := h.mgr.Swap(ctx, "chat", "a", "b"); err != nil {
		t.Fatal(err)
	}
	// Refused by the core: not a finished swap.
	if err := h.mgr.Swap(ctx, "chat", "a", "b"); err == nil {
		t.Fatal("a swap from a model the alias no longer points at succeeded")
	}
	waitFor(t, "a unloaded", func() bool { return phase(h.mgr, "a") == "idle" })
	insts, _ := h.be.List(ctx, map[string]string{LabelModel: "b"})
	if len(insts) != 1 {
		t.Fatalf("runtimes of b: %v", insts)
	}
	h.be.kill(insts[0].ID)
	waitFor(t, "crash noticed", func() bool { return phase(h.mgr, "b") == "idle" })
	loads, swaps, lost := obs.seen()
	if !slices.Equal(loads, []string{"a", "b"}) || !slices.Equal(swaps, []string{"chat"}) || !slices.Equal(lost, []string{"b"}) {
		t.Fatalf("loads %v, swaps %v, lost %v; want [a b], [chat], [b]", loads, swaps, lost)
	}
}

func TestObserverSeesFailedWake(t *testing.T) {
	h, ad := newSleepHarness(t, 4096)
	obs := &fakeObserver{}
	h.cfg.Observer = obs
	h.restart(t)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	ad.wakeErr.Store(true)
	if _, err := h.mgr.Ensure(context.Background(), "a"); err == nil {
		t.Fatal("the wake did not fail")
	}
	if _, _, lost := obs.seen(); !slices.Equal(lost, []string{"a"}) {
		t.Fatalf("lost %v, want [a]", lost)
	}
}

func TestObserverSeesArrivalsAdmissionsAndExits(t *testing.T) {
	h := newHarness(t, 1000) // room for one model
	obs := &fakeObserver{}
	h.cfg.Observer = obs
	h.restart(t)
	ensure(t, h.mgr, "chat").Release()
	ensure(t, h.mgr, "a").Release()
	ensure(t, h.mgr, "b").Release() // evicts a
	// A request whose client goes away during the load arrives but is
	// never admitted.
	h.ad.notReady.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.mgr.Ensure(ctx, "a")
	}()
	waitFor(t, "a loading", func() bool { return phase(h.mgr, "a") == "loading" })
	cancel()
	<-done
	// Admin activations are not requests.
	h.ad.notReady.Store(false)
	waitFor(t, "a ready", func() bool { return phase(h.mgr, "a") == "ready" })
	if err := h.mgr.Activate(context.Background(), "a", state.Pinned); err != nil {
		t.Fatal(err)
	}
	arrived, admitted, exits := obs.requests()
	if want := []string{"a:idle", "a:ready", "b:idle", "a:idle"}; !slices.Equal(arrived, want) {
		t.Errorf("arrived %v, want %v", arrived, want)
	}
	if want := []string{"a", "a", "b"}; !slices.Equal(admitted, want) {
		t.Errorf("admitted %v, want %v", admitted, want)
	}
	if want := []string{"a:unload:evicted:b", "b:unload:evicted:a"}; !slices.Equal(exits, want) {
		t.Errorf("exits %v, want %v", exits, want)
	}
}

func TestObserverSeesSleepExits(t *testing.T) {
	h, _ := newSleepHarness(t, 4096)
	obs := &fakeObserver{}
	h.cfg.Observer = obs
	h.restart(t)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	ensure(t, h.mgr, "a").Release()
	arrived, _, exits := obs.requests()
	if want := []string{"a:sleep:standby:"}; !slices.Equal(exits, want) {
		t.Errorf("exits %v, want %v", exits, want)
	}
	if want := []string{"a:idle", "a:sleeping"}; !slices.Equal(arrived, want) {
		t.Errorf("arrived %v, want %v", arrived, want)
	}
}
