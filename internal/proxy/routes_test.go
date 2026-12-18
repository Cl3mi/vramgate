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
		model:    catalog.Model{ID: "rr", Modality: catalog.ModalityRerank},
		rewriter: rw,
		target:   Target{Endpoint: upstream.URL, Timeout: time.Minute, Release: func() { released.Add(1) }},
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
	if rw.route != "/v1/rerank" || rw.model != "rr" {
		t.Errorf("Rewrite got route %q model %q; want the route and the resolved model", rw.route, rw.model)
	}

	// Errors from the runtime keep their status and become OpenAI errors.
	req := httptest.NewRequest(http.MethodPost, "/v1/rerank", strings.NewReader(`{"model":"rr"}`))
	req.Header.Set("X-Fail", "1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity || errorCode(t, rec) != "upstream_error" || !strings.Contains(rec.Body.String(), `"message":"answer"`) {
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
		model:    catalog.Model{ID: "rr", Modality: catalog.ModalityRerank},
		rewriter: &fakeRewriter{err: errors.New(`"documents" must not be empty`)},
		target:   Target{Endpoint: "http://127.0.0.1:1", Timeout: time.Minute, Release: func() { released.Add(1) }},
	}
	rec := postTo(t, New(res, discard), "/v1/rerank", "application/json", []byte(`{"model":"rr"}`))
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_request" || !strings.Contains(rec.Body.String(), "documents") {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if len(res.calls) != 0 || released.Load() != 0 {
		t.Fatalf("a rejected request loaded the model: Ensure calls %v, releases %d", res.calls, released.Load())
	}
}

func TestRewrittenRouteErrorsUseTheOpenAIFormat(t *testing.T) {
	long := strings.Repeat("x", 3000)
	for name, tc := range map[string]struct {
		body, want string
		status     int
	}{
		"json error field": {`{"error":"bad input","error_type":"Validation"}`, `"message":"bad input"`, http.StatusUnprocessableEntity},
		"plain text":       {"boom", `"message":"boom"`, http.StatusInternalServerError},
		"long":             {long, `"message":"` + strings.Repeat("x", maxErrorMessage) + `"`, http.StatusBadRequest},
	} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		}))
		res := &fakeResolver{
			model:    catalog.Model{ID: "rr", Modality: catalog.ModalityRerank},
			rewriter: &fakeRewriter{},
			target:   Target{Endpoint: upstream.URL, Timeout: time.Minute},
		}
		rec := postTo(t, New(res, discard), "/v1/rerank", "application/json", []byte(`{"model":"rr"}`))
		upstream.Close()
		if rec.Code != tc.status || errorCode(t, rec) != "upstream_error" || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s: got %d %s", name, rec.Code, rec.Body)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type = %q", name, ct)
		}
	}
}

func TestUpstreamURLIsCanonical(t *testing.T) {
	var gotURI string
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		gotURI = r.RequestURI
	}))
	defer upstream.Close()
	res := &fakeResolver{target: Target{Endpoint: upstream.URL, Timeout: time.Minute}}
	for _, path := range []string{"/v1/chat/completions?level=1", "/v1/chat/completions?"} {
		gotURI = ""
		if rec := postTo(t, New(res, discard), path, "application/json", []byte(`{"model":"m"}`)); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		if gotURI != "/v1/chat/completions" {
			t.Errorf("%s reached the runtime as %q", path, gotURI)
		}
	}
	// A percent-encoded spelling of a route path is not the route, and
	// never reaches a runtime (the handler is mounted by exact path).
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/complet%69ons?level=1", strings.NewReader(`{"model":"m"}`))
	req.URL.Path = "/v1/chat/completions" // what the mux hands the handler after decoding
	req.URL.RawPath = "/v1/chat/complet%69ons"
	gotURI = ""
	rec := httptest.NewRecorder()
	New(res, discard).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotURI != "/v1/chat/completions" {
		t.Errorf("encoded path: %d, runtime saw %q", rec.Code, gotURI)
	}
}

func TestJSONModelKeyMustBeUnambiguous(t *testing.T) {
	res := &fakeResolver{}
	h := New(res, discard)
	for _, body := range []string{`{"model":"a","MODEL":"b"}`, `{"Model":"a"}`, `{"model":"a","mOdEl":"a"}`} {
		rec := postTo(t, h, "/v1/chat/completions", "application/json", []byte(body))
		if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_request" {
			t.Errorf("%s: got %d %s", body, rec.Code, rec.Body)
		}
	}
	if len(res.lookups) != 0 {
		t.Fatalf("resolver used: %v", res.lookups)
	}
}

// multipartBody builds a form from raw parts: each is header lines and a body.
func multipartBody(parts ...[2]string) ([]byte, string) {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString("--XB\r\n" + p[0] + "\r\n\r\n" + p[1] + "\r\n")
	}
	b.WriteString("--XB--\r\n")
	return []byte(b.String()), "multipart/form-data; boundary=XB"
}

func TestMultipartModelFieldIsUnambiguous(t *testing.T) {
	const field = `Content-Disposition: form-data; name="model"`
	file := [2]string{`Content-Disposition: form-data; name="file"; filename="a.wav"`, strings.Repeat("a", 200000)}
	for name, tc := range map[string]struct {
		parts [][2]string
		want  string // model, or "" for a 400
	}{
		"duplicate":            {[][2]string{{field, "a"}, {field, "b"}}, ""},
		"duplicate after file": {[][2]string{{field, "a"}, file, {field, "b"}}, ""},
		"quoted-printable":     {[][2]string{{field + "\r\nContent-Transfer-Encoding: quoted-printable", "a=62"}}, ""},
		"base64":               {[][2]string{{field + "\r\nContent-Transfer-Encoding: base64", "YQ=="}}, ""},
		"8bit is fine":         {[][2]string{{field + "\r\nContent-Transfer-Encoding: 8bit", "a"}}, "a"},
		"after a large file":   {[][2]string{file, {field, "a"}}, "a"},
		"filename is no field": {[][2]string{{field + `; filename="x"`, "b"}, {field, "a"}}, "a"},
		// Go cannot parse these dispositions, so it sees no name; another
		// parser may read the part as the model field.
		"unparseable disposition": {[][2]string{{field + "; @@", "b"}, {field, "a"}}, ""},
		"duplicate name param":    {[][2]string{{`Content-Disposition: form-data; name="x"; name="model"`, "b"}, {field, "a"}}, ""},
		"no disposition":          {[][2]string{{"Content-Type: text/plain", "b"}, {field, "a"}}, ""},
		"two dispositions":        {[][2]string{{`Content-Disposition: form-data; name="x"` + "\r\n" + field, "b"}, {field, "a"}}, ""},
	} {
		body, ct := multipartBody(tc.parts...)
		got, err := multipartModel(ct, body)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%s: accepted model %q", name, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, tc.want)
		}
	}
	body, ct := multipartBody([2]string{field, "a"}, [2]string{field, "b"})
	rec := postTo(t, New(&fakeResolver{}, discard), "/v1/audio/transcriptions", ct, body)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_request" || !strings.Contains(rec.Body.String(), "more than one model field") {
		t.Errorf("duplicate over HTTP: %d %s", rec.Code, rec.Body)
	}
	body, ct = multipartBody([2]string{field + "; @@", "b"}, [2]string{field, "a"})
	rec = postTo(t, New(&fakeResolver{}, discard), "/v1/audio/transcriptions", ct, body)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_request" || !strings.Contains(rec.Body.String(), "Content-Disposition") {
		t.Errorf("unparseable disposition over HTTP: %d %s", rec.Code, rec.Body)
	}
}

// idRewriter sends the id of the model it rewrites for as the body.
type idRewriter struct{}

func (idRewriter) Rewrite(_ string, m catalog.Model, _ *http.Request, _ []byte) (adapter.Upstream, error) {
	return adapter.Upstream{Body: []byte(m.ID)}, nil
}

func TestRequestIsRewrittenForTheAdmittedModel(t *testing.T) {
	// A swap between Lookup and Ensure: the alias named "old" when the
	// request was checked, and "new" when it was admitted.
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
	}))
	defer upstream.Close()
	var released atomic.Int32
	res := &fakeResolver{
		model:    catalog.Model{ID: "old", Modality: catalog.ModalityChat},
		rewriter: idRewriter{},
		target: Target{
			Endpoint: upstream.URL, Timeout: time.Minute, Release: func() { released.Add(1) },
			Model: catalog.Model{ID: "new", Modality: catalog.ModalityChat},
		},
	}
	h := New(res, discard)
	rec := postTo(t, h, "/v1/chat/completions", "application/json", []byte(`{"model":"chat"}`))
	if rec.Code != http.StatusOK || gotBody != "new" {
		t.Fatalf("got %d %s, upstream got %q; want the request rewritten for the admitted model", rec.Code, rec.Body, gotBody)
	}

	// Swaps keep the modality; if the admitted model served another, the
	// request could not go to it.
	gotBody = ""
	res.target.Model.Modality = catalog.ModalityEmbed
	rec = postTo(t, h, "/v1/chat/completions", "application/json", []byte(`{"model":"chat"}`))
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "model_unavailable" || gotBody != "" {
		t.Fatalf("modality changed: %d %s, upstream got %q", rec.Code, rec.Body, gotBody)
	}
	if n := released.Load(); n != 2 {
		t.Fatalf("released %d times, want 2", n)
	}
}
