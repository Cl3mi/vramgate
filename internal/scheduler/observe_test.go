package scheduler

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

type fakeObserver struct {
	mu    sync.Mutex
	loads []string
	swaps []string
	lost  []string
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
