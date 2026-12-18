// Package tei runs embedding and reranking models on Hugging Face's Text
// Embeddings Inference server.
package tei

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

const (
	port      = 8080
	modelsDir = "/models"

	// maxClientBatch is Cohere's documented maximum documents per rerank call.
	maxClientBatch = "1000"
)

// reservedArg reports whether a catalog arg (compared on the part before
// "=") overrides vramgate's settings, makes the router fetch weights itself,
// sends data off the host (OpenTelemetry export), or turns on API-key auth
// (the proxy strips Authorization, so every call would fail). The client batch
// size is fixed too: TEI defaults to 32, Cohere allows 1000 documents.
func reservedArg(arg string) bool {
	name, _, _ := strings.Cut(arg, "=")
	switch name {
	case "--model-id", "--revision", "--hostname", "--port", "-p", "--uds-path",
		"--huggingface-hub-cache", "--hf-api-token", "--hf-token", "--otlp-endpoint",
		"--api-key", "--max-client-batch-size":
		return true
	}
	return false
}

// Adapter is the Text Embeddings Inference adapter. It serves
// /v1/embeddings unchanged (TEI speaks the OpenAI format) and translates
// /v1/rerank from the Cohere format to TEI's /rerank.
type Adapter struct{}

var (
	_ adapter.Adapter  = Adapter{}
	_ adapter.Rewriter = Adapter{}
)

// ContainerSpec starts text-embeddings-router on the verified model
// directory. Every cache points at the /tmp tmpfs and the hub is offline,
// so nothing is downloaded or written outside it. Params are not used.
func (Adapter) ContainerSpec(m catalog.Model, modelDir string, _ adapter.Params) (backend.Spec, error) {
	for _, a := range m.Args {
		if reservedArg(a) {
			return backend.Spec{}, fmt.Errorf("model %s: arg %q is set by vramgate", m.ID, a)
		}
	}
	cmd := []string{
		"--model-id", modelsDir,
		"--hostname", "0.0.0.0",
		"--port", strconv.Itoa(port),
		"--json-output",
		"--max-client-batch-size", maxClientBatch,
	}
	return backend.Spec{
		Image: m.Image,
		Cmd:   append(cmd, m.Args...),
		Env: []string{
			"HOME=/tmp", "XDG_CACHE_HOME=/tmp/.cache", "HF_HOME=/tmp/hf", "HUGGINGFACE_HUB_CACHE=/tmp/hf/hub",
			"HF_HUB_OFFLINE=1", "HF_HUB_DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1",
		},
		Mounts:    []backend.Mount{{Source: modelDir, Target: modelsDir, ReadOnly: true}},
		GPU:       true,
		Port:      port,
		MemoryMiB: m.MemoryMiB,
	}, nil
}

// Ready uses TEI's /health, which answers 200 once the model is loaded.
func (Adapter) Ready(ctx context.Context, hc *http.Client, endpoint string) bool {
	return adapter.HealthOK(ctx, hc, endpoint+"/health")
}

// rerankRequest is the Cohere rerank request (as LiteLLM sends it).
// Documents are strings or objects with a "text" field.
type rerankRequest struct {
	Query           string            `json:"query"`
	Documents       []json.RawMessage `json:"documents"`
	TopN            *int              `json:"top_n"`
	ReturnDocuments bool              `json:"return_documents"`
}

// teiRerankRequest is the body of TEI's POST /rerank. Truncate is always set,
// like Cohere cuts long documents silently; the texts are not echoed back
// because the adapter takes them from the request by index.
type teiRerankRequest struct {
	Query      string   `json:"query"`
	Texts      []string `json:"texts"`
	RawScores  bool     `json:"raw_scores"`
	Truncate   bool     `json:"truncate"`
	ReturnText bool     `json:"return_text"`
}

// teiRank is one element of TEI's /rerank response.
type teiRank struct {
	Index int     `json:"index"`
	Score float64 `json:"score"`
}

type rerankResult struct {
	Index          int       `json:"index"`
	RelevanceScore float64   `json:"relevance_score"`
	Document       *document `json:"document,omitempty"`
}

type document struct {
	Text string `json:"text"`
}

type rerankResponse struct {
	ID      string         `json:"id"`
	Results []rerankResult `json:"results"`
	Model   string         `json:"model"`
}

// Rewrite translates /v1/rerank; other routes pass unchanged.
func (Adapter) Rewrite(route string, m catalog.Model, _ *http.Request, body []byte) (adapter.Upstream, error) {
	if route != "/v1/rerank" {
		return adapter.Upstream{}, nil
	}
	var req rerankRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return adapter.Upstream{}, fmt.Errorf("invalid rerank request: %w", err)
	}
	if req.Query == "" {
		return adapter.Upstream{}, errors.New(`rerank request needs a "query"`)
	}
	if len(req.Documents) == 0 {
		return adapter.Upstream{}, errors.New(`rerank request needs "documents"`)
	}
	if req.TopN != nil && *req.TopN < 1 {
		return adapter.Upstream{}, errors.New(`"top_n" must be at least 1`)
	}
	texts := make([]string, len(req.Documents))
	for i, raw := range req.Documents {
		t, err := documentText(raw)
		if err != nil {
			return adapter.Upstream{}, fmt.Errorf("documents[%d]: %w", i, err)
		}
		texts[i] = t
	}
	out, err := json.Marshal(teiRerankRequest{Query: req.Query, Texts: texts, Truncate: true})
	if err != nil {
		return adapter.Upstream{}, err
	}
	topN := len(texts)
	if req.TopN != nil {
		topN = min(*req.TopN, topN)
	}
	return adapter.Upstream{
		Path:        "/rerank",
		Body:        out,
		ContentType: "application/json",
		Response: func(resp []byte) ([]byte, error) {
			return rerankResults(resp, texts, topN, req.ReturnDocuments, m.ID)
		},
	}, nil
}

// documentText accepts a document as a string or as {"text": "..."}.
func documentText(raw json.RawMessage) (string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var d struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(raw, &d); err != nil || d.Text == nil {
		return "", errors.New(`must be a string or an object with a "text" field`)
	}
	return *d.Text, nil
}

// rerankResults turns TEI's ranks into the Cohere response: sorted by
// score, best first, and cut to topN.
func rerankResults(resp []byte, texts []string, topN int, withDocs bool, model string) ([]byte, error) {
	var ranks []teiRank
	if err := json.Unmarshal(resp, &ranks); err != nil {
		return nil, fmt.Errorf("decode TEI rerank response: %w", err)
	}
	if len(ranks) != len(texts) {
		return nil, fmt.Errorf("TEI ranked %d documents, sent %d", len(ranks), len(texts))
	}
	slices.SortStableFunc(ranks, func(a, b teiRank) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.Index, b.Index))
	})
	out := rerankResponse{ID: newID(), Results: make([]rerankResult, 0, topN), Model: model}
	for _, r := range ranks[:topN] {
		if r.Index < 0 || r.Index >= len(texts) {
			return nil, fmt.Errorf("TEI returned document index %d of %d", r.Index, len(texts))
		}
		res := rerankResult{Index: r.Index, RelevanceScore: r.Score}
		if withDocs {
			res.Document = &document{Text: texts[r.Index]}
		}
		out.Results = append(out.Results, res)
	}
	return json.Marshal(out)
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return "rerank-" + hex.EncodeToString(b)
}
