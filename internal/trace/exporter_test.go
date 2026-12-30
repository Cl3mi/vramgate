package trace

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckEndpoint(t *testing.T) {
	for _, c := range []struct {
		raw string
		ok  bool
	}{
		{"https://traces:4318", true},
		{"https://traces:4318/", true},
		{"http://127.0.0.1:4318", true},
		{"http://localhost:4318", true},
		{"http://[::1]:4318", true},
		{"http://tempo:4318", false},
		{"http://10.0.0.1:4318", false},
		{"ftp://traces:4318", false},
		{"https://u:p@traces:4318", false},
		{"https://traces:4318/?a=1", false},
		{"https://traces:4318/#x", false},
		{"https://", false},
		{"traces:4318", false},
	} {
		_, err := CheckEndpoint(c.raw)
		if (err == nil) != c.ok {
			t.Errorf("CheckEndpoint(%q) = %v, want ok %v", c.raw, err, c.ok)
		}
	}
}

// receiver is an OTLP endpoint that counts the spans of each POST.
type receiver struct {
	mu      sync.Mutex
	batches []int
	paths   []string
	types   []string
	status  int
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	var v struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []json.RawMessage `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	n := -1
	if json.Unmarshal(body, &v) == nil && len(v.ResourceSpans) == 1 && len(v.ResourceSpans[0].ScopeSpans) == 1 {
		n = len(v.ResourceSpans[0].ScopeSpans[0].Spans)
	}
	r.mu.Lock()
	r.batches = append(r.batches, n)
	r.paths = append(r.paths, req.URL.Path)
	r.types = append(r.types, req.Header.Get("Content-Type"))
	status := r.status
	r.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
	}
}

func (r *receiver) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := 0
	for _, n := range r.batches {
		t += n
	}
	return t
}

func span(i int) *SpanData {
	t0 := time.Unix(1767052800, 0)
	return &SpanData{Name: "s", Kind: Internal, Ctx: SpanContext{TraceID: TraceID{1}, SpanID: SpanID{byte(i), 1}, Sampled: true}, Start: t0, End: t0}
}

func newTestBatch(t *testing.T, cfg BatchConfig) *Batch {
	t.Helper()
	b, err := NewBatch(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBatchPostsToV1Traces(t *testing.T) {
	r := &receiver{}
	srv := httptest.NewServer(r)
	defer srv.Close()
	b := newTestBatch(t, BatchConfig{Endpoint: srv.URL + "/"})
	for i := range 3 {
		b.Export(span(i))
	}
	if err := b.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.total() != 3 {
		t.Fatalf("receiver got %v spans, want 3", r.batches)
	}
	if r.paths[0] != "/v1/traces" || r.types[0] != "application/json" {
		t.Fatalf("POST %s with %s", r.paths[0], r.types[0])
	}
}

func TestBatchSizeAndInterval(t *testing.T) {
	r := &receiver{}
	srv := httptest.NewServer(r)
	defer srv.Close()
	b := newTestBatch(t, BatchConfig{Endpoint: srv.URL, Interval: 50 * time.Millisecond})
	for i := range 600 {
		b.Export(span(i))
	}
	deadline := time.Now().Add(5 * time.Second)
	for r.total() < 600 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	r.mu.Lock()
	batches := append([]int(nil), r.batches...)
	r.mu.Unlock()
	if r.total() != 600 || len(batches) < 2 {
		t.Fatalf("batches %v, want 600 spans in at least 2", batches)
	}
	for _, n := range batches {
		if n > 512 {
			t.Fatalf("batch of %d spans, more than 512", n)
		}
	}
	// One more span goes out on the interval, without Shutdown.
	b.Export(span(1))
	deadline = time.Now().Add(2 * time.Second)
	for r.total() < 601 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if r.total() != 601 {
		t.Fatal("a lone span was not sent on the interval")
	}
	_ = b.Shutdown(context.Background())
}

func TestBatchDropsWhenFull(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	var dropped atomic.Int64
	b := newTestBatch(t, BatchConfig{Endpoint: srv.URL, QueueSize: 4, BatchSize: 2, Interval: time.Millisecond, OnDrop: func(n int) { dropped.Add(int64(n)) }})
	began := time.Now()
	for i := range 20 {
		b.Export(span(i))
	}
	if d := time.Since(began); d > 100*time.Millisecond {
		t.Fatalf("Export blocked for %s", d)
	}
	if dropped.Load() < 14 {
		t.Fatalf("dropped %d of 20 with a queue of 4 and one batch of 2 in flight, want at least 14", dropped.Load())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_ = b.Shutdown(ctx)
}

func TestBatchFailureCounted(t *testing.T) {
	r := &receiver{status: http.StatusInternalServerError}
	srv := httptest.NewServer(r)
	defer srv.Close()
	var failures atomic.Int64
	b := newTestBatch(t, BatchConfig{Endpoint: srv.URL, OnFailure: func() { failures.Add(1) }})
	b.Export(span(1))
	if err := b.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if failures.Load() != 1 || len(r.batches) != 1 {
		t.Fatalf("failures %d, posts %d; want 1 and 1 (no retry)", failures.Load(), len(r.batches))
	}
}

func TestShutdownBounded(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	var dropped atomic.Int64
	b := newTestBatch(t, BatchConfig{Endpoint: srv.URL, OnDrop: func(n int) { dropped.Add(int64(n)) }})
	for i := range 10 {
		b.Export(span(i))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if err := b.Shutdown(ctx); err == nil {
		t.Fatal("Shutdown against a stuck endpoint returned nil")
	}
	if d := time.Since(began); d > time.Second {
		t.Fatalf("Shutdown took %s with a 200ms budget", d)
	}
	if dropped.Load() != 10 {
		t.Fatalf("dropped %d, want the 10 unsent spans counted", dropped.Load())
	}
	b.Export(span(11)) // after Shutdown: dropped, no panic
}

func TestNewBatchRefusesBadEndpoint(t *testing.T) {
	if _, err := NewBatch(BatchConfig{Endpoint: "http://tempo:4318"}); err == nil {
		t.Fatal("plain HTTP to a non-loopback host accepted")
	}
}
