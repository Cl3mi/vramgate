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
	"testing"
	"time"
)

type fakeResolver struct {
	target Target
	err    error
	calls  []string
}

func (f *fakeResolver) Ensure(_ context.Context, model string) (Target, error) {
	f.calls = append(f.calls, model)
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
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	res := &fakeResolver{target: Target{Endpoint: upstream.URL, Timeout: time.Minute}}

	body := `{"model":"qwen","messages":[]}`
	rec := post(t, New(res, discard), body, map[string]string{"Authorization": "Bearer secret"})

	if rec.Code != http.StatusOK || rec.Body.String() != `{"ok":true}` {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
	if gotAuth != "" {
		t.Errorf("Authorization leaked upstream: %q", gotAuth)
	}
	if gotBody != body || gotPath != "/v1/chat/completions" {
		t.Errorf("upstream got path %q body %q", gotPath, gotBody)
	}
	if len(res.calls) != 1 || res.calls[0] != "qwen" {
		t.Errorf("resolver calls = %v", res.calls)
	}
}

func TestStreamsServerSentEvents(t *testing.T) {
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
	front := httptest.NewServer(New(&fakeResolver{target: Target{Endpoint: upstream.URL, Timeout: time.Minute}}, discard))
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
}

func TestResolverErrorsMapToStatus(t *testing.T) {
	for _, tc := range []struct {
		err        error
		status     int
		code       string
		retryAfter bool
	}{
		{fmt.Errorf("%w: x", ErrUnknownModel), http.StatusNotFound, "model_not_found", false},
		{fmt.Errorf("%w: x", ErrModelNotPulled), http.StatusServiceUnavailable, "model_not_pulled", false},
		{fmt.Errorf("%w: x", ErrUnavailable), http.StatusServiceUnavailable, "model_unavailable", true},
		{context.DeadlineExceeded, http.StatusGatewayTimeout, "timeout", false},
		{errors.New("boom"), http.StatusInternalServerError, "internal_error", false},
	} {
		rec := post(t, New(&fakeResolver{err: tc.err}, discard), `{"model":"x"}`, nil)
		if rec.Code != tc.status || errorCode(t, rec) != tc.code {
			t.Errorf("%v: got %d %q, want %d %q", tc.err, rec.Code, errorCode(t, rec), tc.status, tc.code)
		}
		if got := rec.Header().Get("Retry-After") != ""; got != tc.retryAfter {
			t.Errorf("%v: Retry-After present = %v, want %v", tc.err, got, tc.retryAfter)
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
