package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

// upload builds a transcription request body: an audio file part and, if
// model is not empty, a model field after it.
func upload(t *testing.T, model string) (body []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "a.wav")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("RIFF....WAVEfmt "))
	if model != "" {
		if err := mw.WriteField("model", model); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), mw.FormDataContentType()
}

func postTo(t *testing.T, h http.Handler, path, contentType string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestUnknownPathIsNotFoundBeforeResolving(t *testing.T) {
	res := &fakeResolver{}
	for _, path := range []string{"/v1/foo", "/v1/models/x", "/sleep", "/collective_rpc", "/v1/chat/completions/"} {
		rec := postTo(t, New(res, discard), path, "application/json", []byte(`{"model":"qwen"}`))
		if rec.Code != http.StatusNotFound || errorCode(t, rec) != "not_found" {
			t.Errorf("%s: got %d %s", path, rec.Code, rec.Body)
		}
	}
	if len(res.lookups) != 0 || len(res.calls) != 0 {
		t.Fatalf("resolver used for unknown paths: lookups %v, calls %v", res.lookups, res.calls)
	}
}

func TestModalityMismatchIsBadRequestBeforeLoading(t *testing.T) {
	res := &fakeResolver{model: catalog.Model{ID: "bge", Modality: catalog.ModalityEmbed}}
	rec := post(t, New(res, discard), `{"model":"embed"}`, nil)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "unsupported_model" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "model embed serves embed, not /v1/chat/completions") {
		t.Errorf("message = %s", rec.Body)
	}
	if len(res.calls) != 0 {
		t.Fatalf("Ensure called for a mismatched model: %v", res.calls)
	}
}

func TestEveryRouteReachesItsModalities(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.URL.Path)
	}))
	defer upstream.Close()
	for _, rt := range Routes {
		for _, mod := range rt.Modalities {
			res := &fakeResolver{model: catalog.Model{ID: "m", Modality: mod}, target: Target{Endpoint: upstream.URL, Timeout: time.Minute}}
			body, ct := []byte(`{"model":"m"}`), "application/json"
			if rt.Multipart {
				body, ct = upload(t, "m")
			}
			rec := postTo(t, New(res, discard), rt.Path, ct, body)
			if rec.Code != http.StatusOK || rec.Body.String() != rt.Path {
				t.Errorf("%s with %s: got %d %q", rt.Path, mod, rec.Code, rec.Body)
			}
		}
	}
}

func TestUnknownModelIsNotFoundBeforeLoading(t *testing.T) {
	res := &fakeResolver{lookupErr: fmt.Errorf("%w: %q", ErrUnknownModel, "zzz")}
	rec := post(t, New(res, discard), `{"model":"zzz"}`, nil)
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "model_not_found" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if len(res.calls) != 0 {
		t.Fatalf("Ensure called for an unknown model: %v", res.calls)
	}
}

func TestTranscriptionTakesModelFromMultipart(t *testing.T) {
	var gotBody []byte
	var gotType string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotType = r.Header.Get("Content-Type")
		fmt.Fprint(w, `{"text":"hi"}`)
	}))
	defer upstream.Close()
	res := &fakeResolver{model: catalog.Model{ID: "whisper", Modality: catalog.ModalityASR}, target: Target{Endpoint: upstream.URL, Timeout: time.Minute}}
	body, ct := upload(t, "whisper")
	rec := postTo(t, New(res, discard), "/v1/audio/transcriptions", ct, body)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"text":"hi"}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if len(res.calls) != 1 || res.calls[0] != "whisper" {
		t.Fatalf("resolver calls = %v", res.calls)
	}
	if !bytes.Equal(gotBody, body) || gotType != ct {
		t.Errorf("upload changed on the way: type %q, %d bytes (want %d)", gotType, len(gotBody), len(body))
	}
}

func TestTranscriptionRejectsBadUploads(t *testing.T) {
	res := &fakeResolver{model: catalog.Model{ID: "whisper", Modality: catalog.ModalityASR}}
	h := New(res, discard)
	noModel, ct := upload(t, "")
	long, longCT := upload(t, strings.Repeat("m", maxModelField+1))
	for name, tc := range map[string]struct {
		ct   string
		body []byte
	}{
		"no model field": {ct, noModel},
		"json":           {"application/json", []byte(`{"model":"whisper"}`)},
		"no boundary":    {"multipart/form-data", noModel},
		"long model":     {longCT, long},
	} {
		rec := postTo(t, h, "/v1/audio/transcriptions", tc.ct, tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "multipart/form-data") {
			t.Errorf("%s: got %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(res.calls) != 0 {
		t.Fatalf("resolver called for bad uploads: %v", res.calls)
	}
}

func TestUploadLimitIsSeparateFromJSONLimit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer upstream.Close()
	res := &fakeResolver{model: catalog.Model{ID: "whisper", Modality: catalog.ModalityASR}, target: Target{Endpoint: upstream.URL, Timeout: time.Minute}}
	body, ct := upload(t, "whisper")
	h := New(res, discard)
	h.maxBody = 10 // JSON limit far below the upload
	if rec := postTo(t, h, "/v1/audio/transcriptions", ct, body); rec.Code != http.StatusOK {
		t.Fatalf("upload under the upload limit: %d %s", rec.Code, rec.Body)
	}
	h = New(res, discard).WithUploadLimit(int64(len(body) - 1))
	rec := postTo(t, h, "/v1/audio/transcriptions", ct, body)
	if rec.Code != http.StatusRequestEntityTooLarge || errorCode(t, rec) != "request_too_large" {
		t.Fatalf("upload over the limit: %d %s", rec.Code, rec.Body)
	}
}

// fakeRewriter moves requests to /upstream, wraps the body and rewrites
// the response.
type fakeRewriter struct {
	err     error
	respErr error
	route   string
	model   string
}

func (f *fakeRewriter) Rewrite(route string, m catalog.Model, _ *http.Request, body []byte) (adapter.Upstream, error) {
	f.route, f.model = route, m.ID
	if f.err != nil {
		return adapter.Upstream{}, f.err
	}
	return adapter.Upstream{
		Path:        "/upstream",
		Body:        append([]byte("wrapped:"), body...),
		ContentType: "text/plain",
		Response: func(b []byte) ([]byte, error) {
			if f.respErr != nil {
				return nil, f.respErr
			}
			return append([]byte("rewritten:"), b...), nil
		},
	}, nil
}

func TestRewriterChangesRequestAndResponse(t *testing.T) {
	var gotPath, gotBody, gotType string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotType = r.URL.Path, r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		if r.Header.Get("X-Fail") != "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
		}
		fmt.Fprint(w, "answer")
	}))
	defer upstream.Close()
	rw := &fakeRewriter{}
	var released atomic.Int32
	res := &fakeResolver{
		model:  catalog.Model{ID: "rr", Modality: catalog.ModalityRerank},
		target: Target{Endpoint: upstream.URL, Timeout: time.Minute, Model: catalog.Model{ID: "rr-v2"}, Rewriter: rw, Release: func() { released.Add(1) }},
	}
	h := New(res, discard)
	rec := postTo(t, h, "/v1/rerank", "application/json", []byte(`{"model":"rr"}`))
	if rec.Code != http.StatusOK || rec.Body.String() != "rewritten:answer" {
		t.Fatalf("got %d %q", rec.Code, rec.Body)
	}
	if rec.Header().Get("Content-Length") != fmt.Sprint(len("rewritten:answer")) {
		t.Errorf("Content-Length = %q", rec.Header().Get("Content-Length"))
	}
	if gotPath != "/upstream" || gotBody != `wrapped:{"model":"rr"}` || gotType != "text/plain" {
		t.Errorf("upstream got %q %q %q", gotPath, gotType, gotBody)
	}
	if rw.route != "/v1/rerank" || rw.model != "rr-v2" {
		t.Errorf("Rewrite got route %q model %q; want the route and the resolved model", rw.route, rw.model)
	}

	// Errors from the runtime pass through without the response rewrite.
	req := httptest.NewRequest(http.MethodPost, "/v1/rerank", strings.NewReader(`{"model":"rr"}`))
	req.Header.Set("X-Fail", "1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity || rec.Body.String() != "answer" {
		t.Fatalf("error response: %d %q", rec.Code, rec.Body)
	}

	rw.respErr = errors.New("bad runtime answer")
	rec = postTo(t, h, "/v1/rerank", "application/json", []byte(`{"model":"rr"}`))
	if rec.Code != http.StatusBadGateway || errorCode(t, rec) != "upstream_error" {
		t.Fatalf("failed response rewrite: %d %s", rec.Code, rec.Body)
	}
	if n := released.Load(); n != 3 {
		t.Fatalf("released %d times, want 3", n)
	}
}

func TestRewriteErrorIsBadRequest(t *testing.T) {
	var released atomic.Int32
	res := &fakeResolver{
		model:  catalog.Model{ID: "rr", Modality: catalog.ModalityRerank},
		target: Target{Endpoint: "http://127.0.0.1:1", Timeout: time.Minute, Rewriter: &fakeRewriter{err: errors.New(`"documents" must not be empty`)}, Release: func() { released.Add(1) }},
	}
	rec := postTo(t, New(res, discard), "/v1/rerank", "application/json", []byte(`{"model":"rr"}`))
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_request" || !strings.Contains(rec.Body.String(), "documents") {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if released.Load() != 1 {
		t.Fatal("admission not released after a rewrite error")
	}
}
