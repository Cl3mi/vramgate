package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/trace"
)

func TestMain(m *testing.M) {
	trace.SetStrict(true)
	os.Exit(m.Run())
}

type spans struct {
	mu  sync.Mutex
	all []*trace.SpanData
}

func (s *spans) Export(d *trace.SpanData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, d)
}

func (s *spans) byName(t *testing.T) map[string]*trace.SpanData {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	m := map[string]*trace.SpanData{}
	for _, d := range s.all {
		if m[d.Name] != nil {
			t.Fatalf("span %s exported twice", d.Name)
		}
		m[d.Name] = d
	}
	return m
}

func attrOf(d *trace.SpanData, k trace.Key) any {
	for _, a := range d.Attrs {
		if a.Key == k {
			return a.Value
		}
	}
	return nil
}

// phaseResolver adds PhaseSource to fakeResolver.
type phaseResolver struct {
	*fakeResolver
	phase string
}

func (p phaseResolver) PhaseOf(string) string { return p.phase }

const reqSpan = "POST /v1/chat/completions"

// traced serves one request through a traced handler and returns the
// spans and the response.
func traced(t *testing.T, res Resolver, body string, hdr map[string]string) (map[string]*trace.SpanData, *httptest.ResponseRecorder) {
	t.Helper()
	sp := &spans{}
	h := New(res, discard).WithTracer(trace.New(sp))
	rec := post(t, h, body, hdr)
	return sp.byName(t), rec
}

func TestTraceSuccess(t *testing.T) {
	var gotParent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotParent = r.Header.Get("traceparent")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: 1\n\n")
	}))
	defer upstream.Close()
	fr := &fakeResolver{model: catalog.Model{ID: "qwen", Runtime: "vllm", Modality: catalog.ModalityChat}, target: Target{Endpoint: upstream.URL}}
	sp := &spans{}
	h := New(phaseResolver{fr, "idle"}, discard).WithTracer(trace.New(sp))
	rec := post(t, h, `{"model":"chat","stream":true}`, nil)
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	got := sp.byName(t)
	req, admit, rt := got[reqSpan], got["vramgate.admit"], got["vramgate.runtime"]
	if req == nil || admit == nil || rt == nil || len(got) != 3 {
		t.Fatalf("spans %v, want the request, admit and runtime spans", got)
	}
	if req.Kind != trace.Server || admit.Kind != trace.Internal || rt.Kind != trace.Client {
		t.Fatalf("kinds %d %d %d", req.Kind, admit.Kind, rt.Kind)
	}
	for _, d := range []*trace.SpanData{admit, rt} {
		if d.Ctx.TraceID != req.Ctx.TraceID || d.Parent != req.Ctx.SpanID {
			t.Fatalf("%s is not a child of the request span", d.Name)
		}
	}
	for k, want := range map[trace.Key]any{
		trace.HTTPMethod: "POST", trace.HTTPRoute: "/v1/chat/completions", trace.HTTPStatus: int64(200),
		trace.HTTPBodySize: int64(len(`{"model":"chat","stream":true}`)), trace.ModelRequested: "chat", trace.Model: "qwen",
	} {
		if v := attrOf(req, k); v != want {
			t.Errorf("request span %s = %#v, want %#v", k, v, want)
		}
	}
	if attrOf(admit, trace.Phase) != "idle" || attrOf(admit, trace.Model) != "qwen" {
		t.Errorf("admit attrs %+v", admit.Attrs)
	}
	if attrOf(rt, trace.Runtime) != "vllm" || attrOf(rt, trace.HTTPStatus) != int64(200) {
		t.Errorf("runtime attrs %+v", rt.Attrs)
	}
	if len(rt.Events) != 1 || rt.Events[0].Name != "first_byte" {
		t.Errorf("runtime events %+v, want first_byte", rt.Events)
	}
	if want := (trace.SpanContext{TraceID: rt.Ctx.TraceID, SpanID: rt.Ctx.SpanID, Sampled: true}).Traceparent(); gotParent != want {
		t.Errorf("runtime got traceparent %q, want the runtime span's %q", gotParent, want)
	}
	// The resolver loads under the admit span.
	if sc := trace.SpanContextFrom(fr.ensureCtx); sc.SpanID != admit.Ctx.SpanID {
		t.Errorf("Ensure ran under span %x, want the admit span %x", sc.SpanID, admit.Ctx.SpanID)
	}
}

func TestTraceContinuesTraceparent(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{}`) }))
	defer upstream.Close()
	in := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	parent, _ := trace.ParseTraceparent(in)
	got, _ := traced(t, &fakeResolver{target: Target{Endpoint: upstream.URL}}, `{"model":"chat"}`, map[string]string{"traceparent": in})
	req := got[reqSpan]
	if req == nil || req.Ctx.TraceID != parent.TraceID || req.Parent != parent.SpanID {
		t.Fatalf("request span %+v does not continue %s", req, in)
	}
}

func TestTraceUnsampledNotExported(t *testing.T) {
	var gotParent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotParent = r.Header.Get("traceparent")
		fmt.Fprint(w, `{}`)
	}))
	defer upstream.Close()
	in := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"
	got, rec := traced(t, &fakeResolver{target: Target{Endpoint: upstream.URL}}, `{"model":"chat"}`, map[string]string{"traceparent": in})
	if rec.Code != 200 || len(got) != 0 {
		t.Fatalf("status %d, %d spans exported for an unsampled trace", rec.Code, len(got))
	}
	if !strings.HasPrefix(gotParent, "00-4bf92f3577b34da6a3ce929d0e0e4736-") || !strings.HasSuffix(gotParent, "-00") {
		t.Fatalf("runtime got traceparent %q, want the trace continued unsampled", gotParent)
	}
}

func TestTraceMalformedTraceparentStartsANewTrace(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{}`) }))
	defer upstream.Close()
	got, _ := traced(t, &fakeResolver{target: Target{Endpoint: upstream.URL}}, `{"model":"chat"}`, map[string]string{"traceparent": "garbage"})
	if req := got[reqSpan]; req == nil || req.Parent != (trace.SpanID{}) {
		t.Fatalf("request span %+v, want a root span", req)
	}
}

func TestTraceErrors(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer failing.Close()
	chat := catalog.Model{ID: "qwen", Modality: catalog.ModalityChat}
	for _, tc := range []struct {
		name      string
		res       *fakeResolver
		body      string
		status    int64
		errType   string
		admit     bool
		requested any
	}{
		{"unknown model", &fakeResolver{lookupErr: fmt.Errorf("%w: x", ErrUnknownModel)}, `{"model":"made-up"}`, 404, "model_not_found", false, nil},
		{"bad body", &fakeResolver{}, `nope`, 400, "invalid_request", false, nil},
		{"queue full", &fakeResolver{model: chat, err: ErrQueueFull}, `{"model":"chat"}`, 429, "queue_full", true, "chat"},
		{"upstream 500", &fakeResolver{model: chat, target: Target{Endpoint: failing.URL}}, `{"model":"chat"}`, 500, "upstream_error", true, "chat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := traced(t, tc.res, tc.body, nil)
			req := got[reqSpan]
			if req == nil {
				t.Fatalf("no request span: %v", got)
			}
			if attrOf(req, trace.HTTPStatus) != tc.status || attrOf(req, trace.ErrorType) != tc.errType || !req.Error {
				t.Errorf("request span attrs %+v, error %v", req.Attrs, req.Error)
			}
			if (got["vramgate.admit"] != nil) != tc.admit {
				t.Errorf("admit span present %v, want %v", got["vramgate.admit"] != nil, tc.admit)
			}
			if v := attrOf(req, trace.ModelRequested); v != tc.requested {
				t.Errorf("requested model %#v, want %#v", v, tc.requested)
			}
		})
	}
}

func TestTraceTooLarge(t *testing.T) {
	sp := &spans{}
	h := New(&fakeResolver{}, discard).WithTracer(trace.New(sp))
	h.maxBody = 8
	post(t, h, `{"model":"chat-model-name"}`, nil)
	req := sp.byName(t)[reqSpan]
	if req == nil || attrOf(req, trace.HTTPStatus) != int64(413) || attrOf(req, trace.ErrorType) != "request_too_large" {
		t.Fatalf("request span %+v", req)
	}
}

func TestTraceClientGone(t *testing.T) {
	sp := &spans{}
	res := &fakeResolver{model: catalog.Model{ID: "qwen", Modality: catalog.ModalityChat}, err: context.Canceled}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"chat"}`))
	New(res, discard).WithTracer(trace.New(sp)).ServeHTTP(httptest.NewRecorder(), req)
	d := sp.byName(t)[reqSpan]
	if d == nil || attrOf(d, trace.HTTPStatus) != int64(StatusClientGone) {
		t.Fatalf("request span %+v, want status %d", d, StatusClientGone)
	}
}

// TestNoRequestValuesInSpans: nothing the client sent but the method, the
// route and a known model name reaches a span.
func TestNoRequestValuesInSpans(t *testing.T) {
	const marker = "zq-marker-7f3a"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"`+marker+`"}}]}`)
	}))
	defer upstream.Close()
	hdr := map[string]string{"Authorization": "Bearer " + marker, "X-Custom": marker, "User-Agent": marker}
	body := `{"model":"chat","messages":[{"role":"user","content":"` + marker + `"}],"user":"` + marker + `"}`
	known, _ := traced(t, &fakeResolver{target: Target{Endpoint: upstream.URL}}, body, hdr)
	unknown, _ := traced(t, &fakeResolver{lookupErr: ErrUnknownModel}, `{"model":"`+marker+`"}`, hdr)
	for _, set := range []map[string]*trace.SpanData{known, unknown} {
		for _, d := range set {
			if strings.Contains(d.Name, marker) {
				t.Errorf("span name %q holds the marker", d.Name)
			}
			for _, a := range d.Attrs {
				if strings.Contains(fmt.Sprint(a.Value), marker) {
					t.Errorf("span %s attribute %s holds the marker", d.Name, a.Key)
				}
			}
		}
	}
	if len(known) != 3 || len(unknown) != 1 {
		t.Fatalf("spans %d and %d, want 3 and 1", len(known), len(unknown))
	}
}

func TestUntracedHandlerKeepsClientTraceparent(t *testing.T) {
	var gotParent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotParent = r.Header.Get("traceparent")
		fmt.Fprint(w, `{}`)
	}))
	defer upstream.Close()
	in := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	post(t, New(&fakeResolver{target: Target{Endpoint: upstream.URL}}, discard), `{"model":"chat"}`, map[string]string{"traceparent": in})
	if gotParent != in {
		t.Fatalf("runtime got %q, want the client's traceparent unchanged with tracing off", gotParent)
	}
}
