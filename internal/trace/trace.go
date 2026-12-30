// Package trace records spans of API requests and scheduler work and
// exports them over OTLP/HTTP (JSON). It is a small subset of OpenTelemetry
// tracing, written by hand to keep the module free of dependencies
// (ADR 0009).
//
// A nil *Tracer and a nil *Span are valid and do nothing, so call sites
// need no checks when tracing is off.
package trace

import (
	"context"
	"crypto/rand"
	"sync"
	"time"
)

// TraceID and SpanID are W3C trace context ids.
type (
	TraceID [16]byte
	SpanID  [8]byte
)

// SpanContext identifies a span across process boundaries.
type SpanContext struct {
	TraceID TraceID
	SpanID  SpanID
	Sampled bool
}

// Valid reports whether both ids are set.
func (sc SpanContext) Valid() bool { return sc.TraceID != TraceID{} && sc.SpanID != SpanID{} }

// Kind is a span kind, with OTLP's values.
type Kind int

// Span kinds.
const (
	Internal Kind = 1
	Server   Kind = 2
	Client   Kind = 3
)

// Event is a point in time within a span.
type Event struct {
	Name string
	Time time.Time
}

// SpanData is an ended span, as handed to the Exporter.
type SpanData struct {
	Name   string
	Kind   Kind
	Ctx    SpanContext
	Parent SpanID // zero for a root span
	Start  time.Time
	End    time.Time
	Attrs  []Attr
	Events []Event
	Error  bool
}

// Exporter receives ended, sampled spans. Export must not block.
type Exporter interface {
	Export(*SpanData)
}

// Tracer starts spans and hands them to its Exporter when they end.
type Tracer struct {
	exp Exporter
}

// New returns a Tracer exporting to exp.
func New(exp Exporter) *Tracer { return &Tracer{exp: exp} }

type ctxKey struct{}

// ContextWith returns ctx carrying sc as the current span.
func ContextWith(ctx context.Context, sc SpanContext) context.Context {
	return context.WithValue(ctx, ctxKey{}, sc)
}

// SpanContextFrom returns the current span of ctx, or a zero (invalid) one.
func SpanContextFrom(ctx context.Context) SpanContext {
	sc, _ := ctx.Value(ctxKey{}).(SpanContext)
	return sc
}

// Start starts a span that is a child of ctx's current span, or a root
// span (sampled) if ctx has none. The returned context carries the new span.
func (t *Tracer) Start(ctx context.Context, name string, kind Kind) (context.Context, *Span) {
	if t == nil {
		return ctx, nil
	}
	return t.StartRemote(ctx, SpanContextFrom(ctx), name, kind)
}

// StartRemote starts a span that is a child of parent (from a traceparent
// header, or kept by the scheduler for a waiting request); an invalid
// parent starts a new, sampled trace. A span under an unsampled parent is
// not exported, but carries its ids on.
func (t *Tracer) StartRemote(ctx context.Context, parent SpanContext, name string, kind Kind) (context.Context, *Span) {
	if t == nil {
		return ctx, nil
	}
	s := &Span{exp: t.exp, d: SpanData{Name: name, Kind: kind, Start: time.Now()}}
	if parent.Valid() {
		s.d.Ctx.TraceID, s.d.Ctx.Sampled = parent.TraceID, parent.Sampled
		s.d.Parent = parent.SpanID
	} else {
		_, _ = rand.Read(s.d.Ctx.TraceID[:])
		s.d.Ctx.Sampled = true
	}
	_, _ = rand.Read(s.d.Ctx.SpanID[:])
	return ContextWith(ctx, s.d.Ctx), s
}

// Span is a span being recorded. Its methods are safe for concurrent use;
// after End they do nothing.
type Span struct {
	exp   Exporter
	mu    sync.Mutex
	d     SpanData
	ended bool
}

// Context returns the span's ids (zero for a nil span).
func (s *Span) Context() SpanContext {
	if s == nil {
		return SpanContext{}
	}
	return s.d.Ctx // set before the span is shared, never changed
}

// SetAttr sets an attribute, replacing an earlier value of the key. A key
// outside the allowlist or an unsupported value type is dropped (or
// panics, see SetStrict).
func (s *Span) SetAttr(key Key, v any) {
	if s == nil {
		return
	}
	a, ok := attr(key, v)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	for i := range s.d.Attrs {
		if s.d.Attrs[i].Key == key {
			s.d.Attrs[i] = a
			return
		}
	}
	s.d.Attrs = append(s.d.Attrs, a)
}

// Event records a named point in time.
func (s *Span) Event(name string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended {
		s.d.Events = append(s.d.Events, Event{Name: name, Time: time.Now()})
	}
}

// SetError marks the span failed, with errType as error.type.
func (s *Span) SetError(errType string) {
	if s == nil {
		return
	}
	s.SetAttr(ErrorType, errType)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended {
		s.d.Error = true
	}
}

// End ends the span and exports it if it is sampled. Only the first call
// counts.
func (s *Span) End() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	s.d.End = time.Now()
	d := s.d
	s.mu.Unlock()
	if d.Ctx.Sampled && s.exp != nil {
		s.exp.Export(&d)
	}
}
