package scheduler

import (
	"context"
	"sync"
	"testing"

	"github.com/Cl3mi/vramgate/internal/trace"
)

type spanSink struct {
	mu  sync.Mutex
	all []*trace.SpanData
}

func (s *spanSink) Export(d *trace.SpanData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, d)
}

// named returns the spans called name, in the order they ended.
func (s *spanSink) named(name string) []*trace.SpanData {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*trace.SpanData
	for _, d := range s.all {
		if d.Name == name {
			out = append(out, d)
		}
	}
	return out
}

func spanAttr(d *trace.SpanData, k trace.Key) any {
	for _, a := range d.Attrs {
		if a.Key == k {
			return a.Value
		}
	}
	return nil
}

// tracedHarness restarts h with a tracer that collects into the result.
func tracedHarness(t *testing.T, h *harness) (*spanSink, *trace.Tracer) {
	t.Helper()
	trace.SetStrict(true)
	t.Cleanup(func() { trace.SetStrict(false) })
	sink := &spanSink{}
	tr := trace.New(sink)
	h.cfg.Tracer = tr
	h.restart(t)
	return sink, tr
}

// request returns a context carrying a request span (as the proxy's admit
// span would be) and that span's context.
func request(tr *trace.Tracer) (context.Context, trace.SpanContext) {
	ctx, sp := tr.Start(context.Background(), "vramgate.admit", trace.Internal)
	return ctx, sp.Context()
}

func childOf(d *trace.SpanData, parent trace.SpanContext) bool {
	return d.Ctx.TraceID == parent.TraceID && d.Parent == parent.SpanID
}

func TestLoadSpanParentedOnRequest(t *testing.T) {
	h := newHarness(t, 1000) // room for one model
	sink, tr := tracedHarness(t, h)
	ctx, req := request(tr)
	tgt, err := h.mgr.Ensure(ctx, "chat")
	if err != nil {
		t.Fatal(err)
	}
	tgt.Release()
	loads := sink.named("vramgate.load")
	if len(loads) != 1 || !childOf(loads[0], req) {
		t.Fatalf("load spans %+v, want one child of the request %+v", loads, req)
	}
	load := loads[0]
	if spanAttr(load, trace.Model) != "a" || spanAttr(load, trace.Runtime) != "fake" || spanAttr(load, trace.MeasuredMiB) == nil {
		t.Errorf("load attrs %+v", load.Attrs)
	}
	pulls := sink.named("vramgate.image_pull")
	if len(pulls) != 1 || !childOf(pulls[0], load.Ctx) {
		t.Fatalf("image pull spans %+v, want one child of the load", pulls)
	}

	// b's load evicts a: the unload is part of b's request trace.
	ctx, req2 := request(tr)
	tgt, err = h.mgr.Ensure(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	tgt.Release()
	unloads := sink.named("vramgate.unload")
	if len(unloads) != 1 || !childOf(unloads[0], req2) {
		t.Fatalf("unload spans %+v, want one child of b's request", unloads)
	}
	if u := unloads[0]; spanAttr(u, trace.Model) != "a" || spanAttr(u, trace.Reason) != ReasonEvicted || spanAttr(u, trace.By) != "b" {
		t.Errorf("unload attrs %+v", u.Attrs)
	}
	loads = sink.named("vramgate.load")
	if len(loads) != 2 || !childOf(loads[1], req2) || spanAttr(loads[1], trace.Evicted) != "a" {
		t.Fatalf("b's load %+v, want a child of b's request that evicted a", loads[len(loads)-1])
	}
}

func TestLoadWithoutRequestIsRootSpan(t *testing.T) {
	h := newHarness(t, 4096)
	sink, _ := tracedHarness(t, h)
	if err := h.mgr.Activate(context.Background(), "a", "pinned"); err != nil {
		t.Fatal(err)
	}
	loads := sink.named("vramgate.load")
	if len(loads) != 1 || loads[0].Parent != (trace.SpanID{}) || !loads[0].Ctx.Valid() {
		t.Fatalf("load spans %+v, want one root span", loads)
	}
}

func TestWakeAndSleepSpans(t *testing.T) {
	h, _ := newSleepHarness(t, 4096)
	sink, tr := tracedHarness(t, h)
	ensure(t, h.mgr, "a").Release()
	if err := h.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	sleeps := sink.named("vramgate.sleep")
	if len(sleeps) != 1 || sleeps[0].Parent != (trace.SpanID{}) || spanAttr(sleeps[0], trace.Reason) != ReasonStandby {
		t.Fatalf("sleep spans %+v, want one root span for the standby", sleeps)
	}
	ctx, req := request(tr)
	tgt, err := h.mgr.Ensure(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	tgt.Release()
	wakes := sink.named("vramgate.wake")
	if len(wakes) != 1 || !childOf(wakes[0], req) || spanAttr(wakes[0], trace.Model) != "a" {
		t.Fatalf("wake spans %+v, want one child of the request", wakes)
	}
}

func TestWithdrawnRequestLoadSpanEnds(t *testing.T) {
	h := newHarness(t, 4096)
	h.be.pullBlock = make(chan struct{})
	sink, tr := tracedHarness(t, h)
	ctx, req := request(tr)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.mgr.Ensure(ctx, "a")
	}()
	waitFor(t, "the pull", func() bool { return len(h.be.pulls()) == 1 })
	cancel()
	<-done
	close(h.be.pullBlock)
	waitFor(t, "a ready", func() bool { return phase(h.mgr, "a") == "ready" })
	waitFor(t, "the load span", func() bool { return len(sink.named("vramgate.load")) == 1 })
	if l := sink.named("vramgate.load")[0]; !childOf(l, req) {
		t.Fatalf("load span %+v, want a child of the withdrawn request", l)
	}
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(h.mgr.reqSpans); n != 0 {
		t.Fatalf("%d request spans kept after the requests ended", n)
	}
}

func TestPrefetchSpan(t *testing.T) {
	h := newHarness(t, 4096)
	h.cfg.PrefetchImages = true
	sink, _ := tracedHarness(t, h)
	waitFor(t, "the prefetch span", func() bool { return len(sink.named("vramgate.prefetch")) == 1 })
	p := sink.named("vramgate.prefetch")[0]
	if p.Parent != (trace.SpanID{}) || spanAttr(p, trace.Images) != int64(1) || spanAttr(p, trace.ImagesFailed) != int64(0) {
		t.Fatalf("prefetch span %+v", p)
	}
}
