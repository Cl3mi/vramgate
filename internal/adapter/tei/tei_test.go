package tei

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/proxy"
)

func model() catalog.Model {
	return catalog.Model{
		ID:       "bge-reranker",
		Modality: catalog.ModalityRerank,
		Image:    "ghcr.io/huggingface/text-embeddings-inference@sha256:abc",
		Args:     []string{"--max-batch-tokens", "8192"},
	}
}

func TestContainerSpec(t *testing.T) {
	spec, err := Adapter{}.ContainerSpec(model(), "/store/bge@rev", adapter.Params{TotalMiB: 6144})
	if err != nil {
		t.Fatalf("ContainerSpec: %v", err)
	}
	want := backend.Spec{
		Image: "ghcr.io/huggingface/text-embeddings-inference@sha256:abc",
		Cmd: []string{"--model-id", "/models", "--hostname", "0.0.0.0", "--port", "8080", "--json-output",
			"--max-client-batch-size", "1000", "--max-batch-tokens", "8192"},
		Env: []string{
			"HOME=/tmp", "XDG_CACHE_HOME=/tmp/.cache", "HF_HOME=/tmp/hf", "HUGGINGFACE_HUB_CACHE=/tmp/hf/hub",
			"HF_HUB_OFFLINE=1", "HF_HUB_DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1",
		},
		Mounts: []backend.Mount{{Source: "/store/bge@rev", Target: "/models", ReadOnly: true}},
		GPU:    true,
		Port:   8080,
	}
	if !reflect.DeepEqual(spec, want) {
		t.Fatalf("spec = %+v\nwant %+v", spec, want)
	}
}

func TestContainerSpecPassesMemoryMiB(t *testing.T) {
	m := model()
	m.MemoryMiB = 8192
	spec, err := Adapter{}.ContainerSpec(m, "/store/bge@rev", adapter.Params{TotalMiB: 6144})
	if err != nil || spec.MemoryMiB != 8192 {
		t.Fatalf("MemoryMiB = %d, %v; want 8192", spec.MemoryMiB, err)
	}
}

func TestContainerSpecRejectsReservedArgs(t *testing.T) {
	for _, arg := range []string{"--model-id", "--model-id=x/y", "--revision", "--port", "-p", "--hostname",
		"--uds-path", "--huggingface-hub-cache", "--hf-api-token", "--hf-token=t", "--otlp-endpoint=http://x", "--api-key", "--api-key=k", "--max-client-batch-size", "--max-client-batch-size=64"} {
		m := model()
		m.Args = []string{arg, "v"}
		if _, err := (Adapter{}).ContainerSpec(m, "/d", adapter.Params{}); err == nil {
			t.Errorf("arg %q: no error", arg)
		}
	}
	m := model()
	m.Args = []string{"--max-batch-tokens", "8192", "--auto-truncate", "--pooling=cls", "--dtype", "float16"}
	if _, err := (Adapter{}).ContainerSpec(m, "/d", adapter.Params{}); err != nil {
		t.Errorf("allowed args rejected: %v", err)
	}
}

func TestReady(t *testing.T) {
	var ready atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	if (Adapter{}).Ready(context.Background(), srv.Client(), srv.URL) {
		t.Fatal("Ready = true while loading")
	}
	ready.Store(true)
	if !(Adapter{}).Ready(context.Background(), srv.Client(), srv.URL) {
		t.Fatal("Ready = false after loading")
	}
}

func TestEmbeddingsPassUnchanged(t *testing.T) {
	up, err := Adapter{}.Rewrite("/v1/embeddings", model(), nil, []byte(`{"model":"bge","input":"x"}`))
	if err != nil || up.Path != "" || up.Body != nil || up.Response != nil {
		t.Fatalf("Rewrite = %+v, %v; want no change", up, err)
	}
}

func TestRerankRequestTranslation(t *testing.T) {
	body := `{"model":"rerank","query":"q","documents":["a",{"text":"b"}],"top_n":1,"return_documents":true}`
	up, err := Adapter{}.Rewrite("/v1/rerank", model(), nil, []byte(body))
	if err != nil {
		t.Fatalf("Rewrite: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(up.Body, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"query": "q", "texts": []any{"a", "b"}, "raw_scores": false, "truncate": true, "return_text": false}
	if up.Path != "/rerank" || up.ContentType != "application/json" || !reflect.DeepEqual(got, want) {
		t.Fatalf("upstream = %s %s %v\nwant body %v", up.Path, up.ContentType, got, want)
	}
}

func TestRerankRejectsInvalidRequests(t *testing.T) {
	for name, body := range map[string]string{
		"not json":        `{`,
		"no query":        `{"model":"r","documents":["a"]}`,
		"no documents":    `{"model":"r","query":"q","documents":[]}`,
		"zero top_n":      `{"model":"r","query":"q","documents":["a"],"top_n":0}`,
		"bad document":    `{"model":"r","query":"q","documents":[42]}`,
		"object, no text": `{"model":"r","query":"q","documents":[{"title":"a"}]}`,
	} {
		if _, err := (Adapter{}).Rewrite("/v1/rerank", model(), nil, []byte(body)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestRerankResponseTranslation(t *testing.T) {
	up, err := Adapter{}.Rewrite("/v1/rerank", model(), nil, []byte(`{"model":"r","query":"q","documents":["a","b","c"],"top_n":2}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := up.Response([]byte(`[{"index":1,"score":0.2},{"index":2,"score":0.9},{"index":0,"score":0.5}]`))
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	var got rerankResponse
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	want := []rerankResult{{Index: 2, RelevanceScore: 0.9}, {Index: 0, RelevanceScore: 0.5}}
	if !reflect.DeepEqual(got.Results, want) || got.Model != "bge-reranker" || !strings.HasPrefix(got.ID, "rerank-") {
		t.Fatalf("response = %+v, want results %+v", got, want)
	}
	for name, bad := range map[string]string{
		"not json":       `{"error":"x"}`,
		"wrong count":    `[{"index":0,"score":1}]`,
		"index too high": `[{"index":0,"score":1},{"index":1,"score":1},{"index":7,"score":2}]`,
	} {
		if _, err := up.Response([]byte(bad)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// resolver serves one model at a fixed endpoint with the TEI adapter.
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

func TestRerankThroughTheProxy(t *testing.T) {
	var gotPath string
	var gotBody teiRerankRequest
	tei := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		// TEI sorts by score and returns the texts when asked to.
		_, _ = w.Write([]byte(`[{"index":1,"text":"Paris is in France","score":0.98},{"index":0,"text":"Berlin","score":0.01}]`))
	}))
	defer tei.Close()
	front := httptest.NewServer(proxy.New(resolver{endpoint: tei.URL}, slog.New(slog.DiscardHandler)))
	defer front.Close()

	resp, err := http.Post(front.URL+"/v1/rerank", "application/json", strings.NewReader(
		`{"model":"rerank","query":"capital of France?","documents":["Berlin","Paris is in France"],"return_documents":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got rerankResponse
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, decode %v", resp.StatusCode, err)
	}
	want := []rerankResult{
		{Index: 1, RelevanceScore: 0.98, Document: &document{Text: "Paris is in France"}},
		{Index: 0, RelevanceScore: 0.01, Document: &document{Text: "Berlin"}},
	}
	if !reflect.DeepEqual(got.Results, want) {
		t.Fatalf("results = %+v, want %+v", got.Results, want)
	}
	if gotPath != "/rerank" || gotBody.Query != "capital of France?" || len(gotBody.Texts) != 2 || gotBody.ReturnText || !gotBody.Truncate {
		t.Fatalf("TEI got %s %+v", gotPath, gotBody)
	}
}

func TestMalformedRerankIsRejectedBeforeLoading(t *testing.T) {
	var ensured int
	front := httptest.NewServer(proxy.New(resolver{endpoint: "http://127.0.0.1:1", ensured: &ensured}, slog.New(slog.DiscardHandler)))
	defer front.Close()
	for name, body := range map[string]string{
		"no query":     `{"model":"rerank","documents":["a"]}`,
		"no documents": `{"model":"rerank","query":"q"}`,
		"empty list":   `{"model":"rerank","query":"q","documents":[]}`,
	} {
		resp, err := http.Post(front.URL+"/v1/rerank", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, resp.StatusCode)
		}
	}
	if ensured != 0 {
		t.Fatalf("Ensure called %d times for malformed requests", ensured)
	}
}
