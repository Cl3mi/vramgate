package speaches

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/store"
)

const rev = "536b0662742c02347bc0e980a01041f333bce120"

func model() catalog.Model {
	return catalog.Model{
		ID:       "whisper-small",
		Modality: catalog.ModalityASR,
		Image:    "ghcr.io/speaches-ai/speaches@sha256:abc",
		Source:   catalog.Source{Repo: "Systran/faster-whisper-small", Revision: rev, Include: []string{"README.md", "model.bin"}},
	}
}

// pulled returns a model directory whose cache view exists, as
// `vramgate models pull` leaves it.
func pulled(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "whisper-small@"+rev)
	refs := filepath.Join(store.HubViewDir(dir), "models--Systran--faster-whisper-small", "refs")
	if err := os.MkdirAll(refs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refs, "main"), []byte(rev), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestContainerSpec(t *testing.T) {
	dir := pulled(t)
	m := model()
	m.Args = []string{"WHISPER__COMPUTE_TYPE=int8"}
	spec, err := Adapter{}.ContainerSpec(m, dir, adapter.Params{TotalMiB: 6144})
	if err != nil {
		t.Fatalf("ContainerSpec: %v", err)
	}
	want := backend.Spec{
		Image: "ghcr.io/speaches-ai/speaches@sha256:abc",
		Env: []string{
			"HOME=/tmp", "XDG_CACHE_HOME=/tmp/.cache", "HF_HOME=/tmp/hf", "HF_HUB_CACHE=/hub",
			"HF_HUB_OFFLINE=1", "HF_HUB_DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1", "GRADIO_ANALYTICS_ENABLED=False",
			"UVICORN_HOST=0.0.0.0", "UVICORN_PORT=8000",
			"ENABLE_UI=false", "STT_MODEL_TTL=-1", "LOG_LEVEL=info",
			"WHISPER__COMPUTE_TYPE=int8",
		},
		Mounts: []backend.Mount{{Source: dir + ".hub", Target: "/hub", ReadOnly: true}},
		Groups: []int{1000},
		GPU:    true,
		Port:   8000,
	}
	if !reflect.DeepEqual(spec, want) {
		t.Fatalf("spec = %+v\nwant %+v", spec, want)
	}
}

func TestContainerSpecPassesMemoryMiB(t *testing.T) {
	m := model()
	m.MemoryMiB = 8192
	spec, err := Adapter{}.ContainerSpec(m, pulled(t), adapter.Params{TotalMiB: 6144})
	if err != nil || spec.MemoryMiB != 8192 {
		t.Fatalf("MemoryMiB = %d, %v; want 8192", spec.MemoryMiB, err)
	}
}

func TestContainerSpecNeedsTheCacheView(t *testing.T) {
	_, err := Adapter{}.ContainerSpec(model(), filepath.Join(t.TempDir(), "whisper-small@"+rev), adapter.Params{})
	if !errors.Is(err, adapter.ErrIncompleteStore) || !strings.Contains(err.Error(), "vramgate models pull whisper-small") {
		t.Fatalf("err = %v, want ErrIncompleteStore asking for a re-pull", err)
	}
}

func TestContainerSpecTakesOnlyWhisperSettings(t *testing.T) {
	dir := pulled(t)
	for _, arg := range []string{"--port", "HF_HUB_OFFLINE=0", "UVICORN_PORT=1", "WHISPER__X", "whisper__x=1"} {
		m := model()
		m.Args = []string{arg}
		if _, err := (Adapter{}).ContainerSpec(m, dir, adapter.Params{}); err == nil {
			t.Errorf("arg %q: no error", arg)
		}
	}
}

func TestReady(t *testing.T) {
	var ready atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" || !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	if (Adapter{}).Ready(context.Background(), srv.Client(), srv.URL) {
		t.Fatal("Ready = true while starting")
	}
	ready.Store(true)
	if !(Adapter{}).Ready(context.Background(), srv.Client(), srv.URL) {
		t.Fatal("Ready = false once up")
	}
}

var audio = []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00")

// transcription builds a request as the OpenAI client sends it: the file,
// then the model and other fields.
func transcription(t *testing.T, model string) (*http.Request, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "hello.wav")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(audio)
	for _, kv := range [][2]string{{"model", model}, {"language", "en"}, {"response_format", "json"}} {
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(buf.Bytes()))
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r, buf.Bytes()
}

// parseForm reads a multipart body into its fields and files.
func parseForm(t *testing.T, contentType string, body []byte) (fields map[string]string, files map[string][]byte) {
	t.Helper()
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(bytes.NewReader(body), params["boundary"]).ReadForm(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	fields, files = map[string]string{}, map[string][]byte{}
	for k, v := range form.Value {
		fields[k] = v[0]
	}
	for k, fh := range form.File {
		f, err := fh[0].Open()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(f)
		_ = f.Close()
		files[k+":"+fh[0].Filename] = data
	}
	return fields, files
}

func TestRewriteReplacesOnlyTheModelField(t *testing.T) {
	r, body := transcription(t, "whisper-small")
	up, err := Adapter{}.Rewrite("/v1/audio/transcriptions", model(), r, body)
	if err != nil {
		t.Fatalf("Rewrite: %v", err)
	}
	if up.Path != "" || up.Response != nil {
		t.Errorf("Upstream = %+v; want the same path and response", up)
	}
	fields, files := parseForm(t, up.ContentType, up.Body)
	want := map[string]string{"model": "Systran/faster-whisper-small", "language": "en", "response_format": "json"}
	if !reflect.DeepEqual(fields, want) {
		t.Errorf("fields = %v, want %v", fields, want)
	}
	if !bytes.Equal(files["file:hello.wav"], audio) {
		t.Errorf("files = %v, want hello.wav unchanged", files)
	}
}

func TestRewriteRejectsBrokenMultipart(t *testing.T) {
	r, body := transcription(t, "whisper-small")
	if _, err := (Adapter{}).Rewrite("/v1/audio/transcriptions", model(), r, body[:len(body)-10]); err == nil {
		t.Fatal("truncated body accepted")
	}
	r.Header.Set("Content-Type", "application/json")
	if _, err := (Adapter{}).Rewrite("/v1/audio/transcriptions", model(), r, body); err == nil {
		t.Fatal("non-multipart body accepted")
	}
}

// resolver serves one model at a fixed endpoint with the speaches adapter.
type resolver struct {
	endpoint string
	ensured  *int // counts Ensure calls if set
}

func (r resolver) Lookup(string) (catalog.Model, error) { return model(), nil }

func (r resolver) RewriterFor(catalog.Model) adapter.Rewriter { return Adapter{} }

func (r resolver) Ensure(context.Context, string) (proxy.Target, error) {
	if r.ensured != nil {
		*r.ensured++
	}
	return proxy.Target{Endpoint: r.endpoint, Timeout: time.Minute}, nil
}

func TestTranscriptionThroughTheProxy(t *testing.T) {
	var fields map[string]string
	var files map[string][]byte
	speaches := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		fields, files = parseForm(t, r.Header.Get("Content-Type"), data)
		fmt.Fprint(w, `{"text":"hello"}`)
	}))
	defer speaches.Close()
	front := httptest.NewServer(proxy.New(resolver{endpoint: speaches.URL}, slog.New(slog.DiscardHandler)))
	defer front.Close()

	r, body := transcription(t, "asr")
	resp, err := http.Post(front.URL+"/v1/audio/transcriptions", r.Header.Get("Content-Type"), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(got) != `{"text":"hello"}` {
		t.Fatalf("response = %d %s", resp.StatusCode, got)
	}
	if fields["model"] != "Systran/faster-whisper-small" || !bytes.Equal(files["file:hello.wav"], audio) {
		t.Fatalf("speaches got fields %v, files %v", fields, files)
	}
}

func TestBrokenUploadIsRejectedBeforeLoading(t *testing.T) {
	var ensured int
	front := httptest.NewServer(proxy.New(resolver{endpoint: "http://127.0.0.1:1", ensured: &ensured}, slog.New(slog.DiscardHandler)))
	defer front.Close()
	r, body := transcription(t, "asr")
	// cut the body off after the model field: the closing boundary is missing
	cut := body[:bytes.LastIndex(body, []byte("--"+boundaryOf(r.Header.Get("Content-Type"))+"--"))]
	resp, err := http.Post(front.URL+"/v1/audio/transcriptions", r.Header.Get("Content-Type"), bytes.NewReader(cut))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || ensured != 0 {
		t.Fatalf("status %d, Ensure called %d times; want 400 and 0", resp.StatusCode, ensured)
	}
}

func boundaryOf(contentType string) string {
	_, params, _ := mime.ParseMediaType(contentType)
	return params["boundary"]
}
