package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

type fakeResolver struct {
	target    Target
	err       error
	calls     []string
	model     catalog.Model // what Lookup returns; a chat model named as asked if unset
	lookupErr error
	lookups   []string
	rewriter  adapter.Rewriter // what RewriterFor returns
	ensureCtx context.Context  // the context of the last Ensure
}

func (f *fakeResolver) RewriterFor(catalog.Model) adapter.Rewriter { return f.rewriter }

func (f *fakeResolver) Lookup(name string) (catalog.Model, error) {
	f.lookups = append(f.lookups, name)
	if f.lookupErr != nil {
		return catalog.Model{}, f.lookupErr
	}
	if f.model.ID == "" {
		return catalog.Model{ID: name, Modality: catalog.ModalityChat}, nil
	}
	return f.model, nil
}

func (f *fakeResolver) Ensure(ctx context.Context, model string) (Target, error) {
	f.calls = append(f.calls, model)
	f.ensureCtx = ctx
	return f.target, f.err
}

var discard = slog.New(slog.DiscardHandler)

func post(t *testing.T, h http.Handler, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body %q is not OpenAI-shaped: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}

func TestForwardsRequestAndStripsCredentials(t *testing.T) {
	var gotAuth, gotBody, gotPath string
	var gotOther []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		for _, k := range []string{"Cookie", "X-Api-Key", "Api-Key"} {
			if v := r.Header.Get(k); v != "" {
				gotOther = append(gotOther, k)
			}
		}
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	res := &fakeResolver{target: Target{Endpoint: upstream.URL, Timeout: time.Minute}}

	body := `{"model":"qwen","messages":[]}`
	rec := post(t, New(res, discard), body, map[string]string{"Authorization": "Bearer secret", "Cookie": "a=b", "X-Api-Key": "k", "Api-Key": "k"})

	if rec.Code != http.StatusOK || rec.Body.String() != `{"ok":true}` {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
	if gotAuth != "" {
		t.Errorf("Authorization leaked upstream: %q", gotAuth)
	}
	if len(gotOther) != 0 {
		t.Errorf("credential headers leaked upstream: %v", gotOther)
	}
	if gotBody != body || gotPath != "/v1/chat/completions" {
		t.Errorf("upstream got path %q body %q", gotPath, gotBody)
	}
	if len(res.calls) != 1 || res.calls[0] != "qwen" {
		t.Errorf("resolver calls = %v", res.calls)
	}
}

// bodyRewriter replaces the request body only, like the vLLM adapter.
type bodyRewriter struct{}

func (bodyRewriter) Rewrite(_ string, _ catalog.Model, _ *http.Request, body []byte) (adapter.Upstream, error) {
	return adapter.Upstream{Body: body, ContentType: "application/json"}, nil
}

func TestStreamsServerSentEvents(t *testing.T) {
	// A rewriter without a response transform must not buffer the stream.
	for name, rw := range map[string]adapter.Rewriter{"unchanged": nil, "body rewritten": bodyRewriter{}} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: 1\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer upstream.Close()
			defer close(release)
			res := &fakeResolver{target: Target{Endpoint: upstream.URL, Timeout: time.Minute}, rewriter: rw}
			front := httptest.NewServer(New(res, discard))
			defer front.Close()

			resp, err := http.Post(front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"qwen","stream":true}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			first := make(chan string, 1)
			go func() {
				line, _ := bufio.NewReader(resp.Body).ReadString('\n')
				first <- line
			}()
			select {
			case line := <-first:
				if line != "data: 1\n" {
					t.Fatalf("first line = %q", line)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("first event not flushed before the upstream finished")
			}
		})
	}
}

func TestResolverErrorsMapToStatus(t *testing.T) {
	for _, tc := range []struct {
		err        error
		status     int
		code       string
		retryAfter string
	}{
		{fmt.Errorf("%w: x", ErrUnknownModel), http.StatusNotFound, "model_not_found", ""},
		{fmt.Errorf("%w: x", ErrModelNotPulled), http.StatusServiceUnavailable, "model_not_pulled", ""},
		{fmt.Errorf("%w: x", ErrUnavailable), http.StatusServiceUnavailable, "model_unavailable", "30"},
		{fmt.Errorf("%w: x", ErrQueueFull), http.StatusTooManyRequests, "queue_full", "5"},
		{context.DeadlineExceeded, http.StatusGatewayTimeout, "timeout", ""},
		{errors.New("boom"), http.StatusInternalServerError, "internal_error", ""},
	} {
		rec := post(t, New(&fakeResolver{err: tc.err}, discard), `{"model":"x"}`, nil)
		if rec.Code != tc.status || errorCode(t, rec) != tc.code {
			t.Errorf("%v: got %d %q, want %d %q", tc.err, rec.Code, errorCode(t, rec), tc.status, tc.code)
		}
		if got := rec.Header().Get("Retry-After"); got != tc.retryAfter {
			t.Errorf("%v: Retry-After = %q, want %q", tc.err, got, tc.retryAfter)
		}
	}
}

func TestRejectsBadRequests(t *testing.T) {
	res := &fakeResolver{}
	h := New(res, discard)
	if rec := post(t, h, `{"messages":[]}`, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("missing model: %d", rec.Code)
	}
	if rec := post(t, h, `not json`, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid JSON: %d", rec.Code)
	}
	h.maxBody = 10
	if rec := post(t, h, `{"model":"qwen","messages":[]}`, nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d", rec.Code)
	}
	if len(res.calls) != 0 {
		t.Errorf("resolver called for bad requests: %v", res.calls)
	}
}

func TestUpstreamDownIsBadGateway(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	rec := post(t, New(&fakeResolver{target: Target{Endpoint: dead.URL, Timeout: time.Minute}}, discard), `{"model":"qwen"}`, nil)
	if rec.Code != http.StatusBadGateway || errorCode(t, rec) != "upstream_error" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
}

func TestResolverErrorDetailReachesClient(t *testing.T) {
	err := fmt.Errorf("%w: run `vramgate models pull m`", ErrModelNotPulled)
	rec := post(t, New(&fakeResolver{err: err}, discard), `{"model":"m"}`, nil)
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if jerr := json.Unmarshal(rec.Body.Bytes(), &body); jerr != nil {
		t.Fatal(jerr)
	}
	if !strings.Contains(body.Error.Message, "run `vramgate models pull m`") {
		t.Errorf("wrapped detail missing from message %q", body.Error.Message)
	}
}

func TestResolverCancellationWritesNothing(t *testing.T) {
	rec := post(t, New(&fakeResolver{err: fmt.Errorf("wait: %w", context.Canceled)}, discard), `{"model":"m"}`, nil)
	if rec.Body.Len() != 0 {
		t.Errorf("body written for cancelled client: %q", rec.Body.String())
	}
}

func TestChunkedInboundBodyGetsContentLength(t *testing.T) {
	var gotCL int64
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCL = r.ContentLength
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
	}))
	defer upstream.Close()
	h := New(&fakeResolver{target: Target{Endpoint: upstream.URL, Timeout: time.Minute}}, discard)

	body := `{"model":"qwen","messages":[]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", io.NopCloser(strings.NewReader(body)))
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || gotBody != body || gotCL != int64(len(body)) {
		t.Errorf("code %d, upstream Content-Length %d body %q", rec.Code, gotCL, gotBody)
	}
}

func TestReleaseRunsAfterTheStreamEnds(t *testing.T) {
	var released atomic.Int32
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-finish
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	target := Target{Endpoint: upstream.URL, Timeout: time.Minute, Release: func() { released.Add(1) }}
	front := httptest.NewServer(New(&fakeResolver{target: target}, discard))
	defer front.Close()

	resp, err := http.Post(front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"qwen","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if line, _ := bufio.NewReader(resp.Body).ReadString('\n'); line != "data: 1\n" {
		t.Fatalf("first line = %q", line)
	}
	if n := released.Load(); n != 0 {
		t.Fatalf("released %d times while streaming, want 0", n)
	}
	close(finish)
	_, _ = io.Copy(io.Discard, resp.Body)
	deadline := time.Now().Add(2 * time.Second)
	for released.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := released.Load(); n != 1 {
		t.Fatalf("released %d times, want 1", n)
	}
}

func TestReleaseRunsWhenUpstreamFails(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	var released atomic.Int32
	target := Target{Endpoint: dead.URL, Timeout: time.Minute, Release: func() { released.Add(1) }}
	post(t, New(&fakeResolver{target: target}, discard), `{"model":"qwen"}`, nil)
	if n := released.Load(); n != 1 {
		t.Fatalf("released %d times, want 1", n)
	}
}

func TestReleaseRunsOnceWhenClientDisconnects(t *testing.T) {
	var released atomic.Int32
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-finish
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	target := Target{Endpoint: upstream.URL, Timeout: time.Minute, Release: func() { released.Add(1) }}
	front := httptest.NewServer(New(&fakeResolver{target: target}, discard))
	defer front.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/chat/completions", strings.NewReader(`{"model":"qwen","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if line, _ := bufio.NewReader(resp.Body).ReadString('\n'); line != "data: 1\n" {
		t.Fatalf("first line = %q", line)
	}
	cancel()
	resp.Body.Close()
	close(finish)
	deadline := time.Now().Add(2 * time.Second)
	for released.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := released.Load(); n != 1 {
		t.Fatalf("released %d times, want 1", n)
	}
	time.Sleep(100 * time.Millisecond)
	if n := released.Load(); n != 1 {
		t.Fatalf("released %d times after the extra wait, want 1", n)
	}
}

func TestReleaseRunsForInvalidEndpoint(t *testing.T) {
	var released atomic.Int32
	target := Target{Endpoint: "://bad", Timeout: time.Minute, Release: func() { released.Add(1) }}
	post(t, New(&fakeResolver{target: target}, discard), `{"model":"qwen"}`, nil)
	if n := released.Load(); n != 1 {
		t.Fatalf("released %d times, want 1", n)
	}
}

func TestReleaseRunsOnGatewayTimeout(t *testing.T) {
	var released atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	target := Target{Endpoint: upstream.URL, Timeout: 50 * time.Millisecond, Release: func() { released.Add(1) }}
	rec := post(t, New(&fakeResolver{target: target}, discard), `{"model":"qwen"}`, nil)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("code %d, want 504", rec.Code)
	}
	if n := released.Load(); n != 1 {
		t.Fatalf("released %d times, want 1", n)
	}
}
