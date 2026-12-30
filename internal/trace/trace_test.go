package trace

import (
	"context"
	"sync"
	"testing"
)

// collector is an Exporter that keeps every span.
type collector struct {
	mu    sync.Mutex
	spans []*SpanData
}

func (c *collector) Export(s *SpanData) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spans = append(c.spans, s)
}

func (c *collector) all() []*SpanData {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*SpanData(nil), c.spans...)
}

func TestNilTracerNoops(t *testing.T) {
	var tr *Tracer
	ctx := context.Background()
	got, sp := tr.Start(ctx, "x", Internal)
	if got != ctx || sp != nil {
		t.Fatalf("nil tracer Start = %v, %v; want ctx unchanged and a nil span", got, sp)
	}
	got, sp = tr.StartRemote(ctx, SpanContext{}, "x", Server)
	if got != ctx || sp != nil {
		t.Fatalf("nil tracer StartRemote = %v, %v", got, sp)
	}
	sp.SetAttr(Model, "m")
	sp.Event("first_byte")
	sp.SetError("timeout")
	sp.End()
	if sc := sp.Context(); sc.Valid() {
		t.Fatalf("nil span has a context: %+v", sc)
	}
}

func TestStartParents(t *testing.T) {
	c := &collector{}
	tr := New(c)
	ctx, root := tr.Start(context.Background(), "root", Server)
	rc := root.Context()
	if !rc.Valid() || !rc.Sampled {
		t.Fatalf("root context %+v, want valid and sampled", rc)
	}
	if SpanContextFrom(ctx) != rc {
		t.Fatalf("context does not carry the root span")
	}
	_, child := tr.Start(ctx, "child", Internal)
	child.End()
	root.End()
	spans := c.all()
	if len(spans) != 2 {
		t.Fatalf("%d spans exported, want 2", len(spans))
	}
	ch, rt := spans[0], spans[1]
	if ch.Ctx.TraceID != rc.TraceID || ch.Parent != rc.SpanID || ch.Ctx.SpanID == rc.SpanID {
		t.Fatalf("child %+v is not a child of %+v", ch, rc)
	}
	if rt.Parent != (SpanID{}) || rt.Name != "root" || rt.Kind != Server {
		t.Fatalf("root %+v", rt)
	}
	if rt.End.Before(rt.Start) {
		t.Fatalf("root ends before it starts")
	}
}

func TestStartRemote(t *testing.T) {
	c := &collector{}
	tr := New(c)
	parent, _ := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	_, sp := tr.StartRemote(context.Background(), parent, "req", Server)
	sp.End()
	s := c.all()[0]
	if s.Ctx.TraceID != parent.TraceID || s.Parent != parent.SpanID {
		t.Fatalf("remote child %+v of %+v", s, parent)
	}

	// An invalid parent starts a new trace.
	_, sp = tr.StartRemote(context.Background(), SpanContext{}, "req", Server)
	sp.End()
	s = c.all()[1]
	if !s.Ctx.Valid() || s.Parent != (SpanID{}) {
		t.Fatalf("root from an invalid parent: %+v", s)
	}
}

func TestUnsampledParentNotExported(t *testing.T) {
	c := &collector{}
	tr := New(c)
	parent, _ := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00")
	ctx, sp := tr.StartRemote(context.Background(), parent, "req", Server)
	_, child := tr.Start(ctx, "child", Internal)
	child.End()
	sp.End()
	if n := len(c.all()); n != 0 {
		t.Fatalf("%d unsampled spans exported", n)
	}
	sc := child.Context()
	if !sc.Valid() || sc.Sampled || sc.TraceID != parent.TraceID {
		t.Fatalf("unsampled child context %+v", sc)
	}
}

func TestAttributesAndEvents(t *testing.T) {
	c := &collector{}
	tr := New(c)
	_, sp := tr.Start(context.Background(), "s", Client)
	sp.SetAttr(Model, "m")
	sp.SetAttr(HTTPStatus, 200)
	sp.SetAttr(MeasuredMiB, int64(5))
	sp.SetAttr(Phase, "idle")
	sp.Event("first_byte")
	sp.SetError("timeout")
	sp.End()
	s := c.all()[0]
	want := map[Key]any{Model: "m", HTTPStatus: int64(200), MeasuredMiB: int64(5), Phase: "idle", ErrorType: "timeout"}
	if len(s.Attrs) != len(want) {
		t.Fatalf("attrs %+v, want %v", s.Attrs, want)
	}
	for _, a := range s.Attrs {
		if want[a.Key] != a.Value {
			t.Errorf("attr %s = %#v, want %#v", a.Key, a.Value, want[a.Key])
		}
	}
	if !s.Error || len(s.Events) != 1 || s.Events[0].Name != "first_byte" || s.Events[0].Time.IsZero() {
		t.Fatalf("error %v events %+v", s.Error, s.Events)
	}
}

func TestSetAttrReplaces(t *testing.T) {
	c := &collector{}
	_, sp := New(c).Start(context.Background(), "s", Internal)
	sp.SetAttr(Model, "a")
	sp.SetAttr(Model, "b")
	sp.End()
	if a := c.all()[0].Attrs; len(a) != 1 || a[0].Value != "b" {
		t.Fatalf("attrs %+v, want Model=b once", a)
	}
}

func TestUnknownKeyPanicsWhenStrict(t *testing.T) {
	SetStrict(true)
	defer SetStrict(false)
	_, sp := New(&collector{}).Start(context.Background(), "s", Internal)
	defer func() {
		if recover() == nil {
			t.Fatal("no panic for a key outside the allowlist")
		}
	}()
	sp.SetAttr(Key("prompt"), "secret")
}

func TestUnknownKeyOrTypeDroppedOtherwise(t *testing.T) {
	c := &collector{}
	_, sp := New(c).Start(context.Background(), "s", Internal)
	sp.SetAttr(Key("prompt"), "secret")
	sp.SetAttr(Model, []byte("bytes"))
	sp.End()
	if a := c.all()[0].Attrs; len(a) != 0 {
		t.Fatalf("attrs %+v, want none", a)
	}
}

func TestEndOnce(t *testing.T) {
	c := &collector{}
	_, sp := New(c).Start(context.Background(), "s", Internal)
	sp.End()
	sp.End()
	sp.SetAttr(Model, "late")
	if n := len(c.all()); n != 1 {
		t.Fatalf("%d exports, want 1", n)
	}
	if a := c.all()[0].Attrs; len(a) != 0 {
		t.Fatalf("attribute set after End reached the export: %+v", a)
	}
}
