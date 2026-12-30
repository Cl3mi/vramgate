package main

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// litellmCatalog has one model per modality, a second chat model that waits
// longer than the chat alias's target, aliases that sort differently from the
// model order, and a target with its own timeouts.
const litellmCatalog = `
version: 1
aliases:
  zz-chat: chat-b
  asr: whisper
models:
  - id: chat-b
    modality: chat
    runtime: llamacpp
    image: example.org/llama@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/chat-b, revision: 0000000000000000000000000000000000000000, include: [b.gguf]}
    vram_estimate_mib: 1024
    load_timeout: 1m
    queue_timeout: 90s
    request_timeout: 2m
  - id: chat-c
    modality: chat
    runtime: llamacpp
    image: example.org/llama@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/chat-c, revision: 0000000000000000000000000000000000000000, include: [c.gguf]}
    vram_estimate_mib: 1024
    request_timeout: 20m
  - id: ocr-a
    modality: ocr
    runtime: llamacpp
    image: example.org/llama@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/ocr-a, revision: 0000000000000000000000000000000000000000, include: [a.gguf, mmproj-a.gguf]}
    vram_estimate_mib: 1024
  - id: embed-a
    modality: embed
    runtime: tei
    image: example.org/tei@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/embed-a, revision: 0000000000000000000000000000000000000000}
    vram_estimate_mib: 512
  - id: rerank-a
    modality: rerank
    runtime: tei
    image: example.org/tei@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/rerank-a, revision: 0000000000000000000000000000000000000000}
    vram_estimate_mib: 512
  - id: whisper
    modality: asr
    runtime: speaches
    image: example.org/speaches@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/whisper, revision: 0000000000000000000000000000000000000000, include: [README.md, model.bin]}
    vram_estimate_mib: 512
    load_timeout: 30s
    queue_timeout: 1m
    request_timeout: 1.5s
`

// renderedConfig is the part of LiteLLM's config the tests look at.
type renderedConfig struct {
	ModelList []struct {
		ModelName     string `yaml:"model_name"`
		LiteLLMParams struct {
			Model         string `yaml:"model"`
			APIBase       string `yaml:"api_base"`
			APIKey        string `yaml:"api_key"`
			Timeout       int    `yaml:"timeout"`
			StreamTimeout int    `yaml:"stream_timeout"`
		} `yaml:"litellm_params"`
		ModelInfo struct {
			Mode string `yaml:"mode"`
		} `yaml:"model_info"`
	} `yaml:"model_list"`
	LiteLLMSettings map[string]any `yaml:"litellm_settings"`
	RouterSettings  map[string]any `yaml:"router_settings"`
	GeneralSettings map[string]any `yaml:"general_settings"`
}

func renderLiteLLM(t *testing.T, catalogYAML string, extra ...string) (string, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(p, []byte(catalogYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := run(context.Background(), func() {}, append([]string{"litellm-config", "--catalog", p}, extra...), &out, discard)
	return out.String(), err
}

func TestLiteLLMConfigModelList(t *testing.T) {
	out, err := renderLiteLLM(t, litellmCatalog, "--api-base", "http://gw:9000/v1")
	if err != nil {
		t.Fatalf("litellm-config: %v", err)
	}
	var cfg renderedConfig
	if err := yaml.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatalf("output is not YAML: %v\n%s", err, out)
	}
	type entry struct {
		model, mode string
		timeout     int
	}
	want := map[string]entry{
		// Every timeout is the orchestrator's wait plus 5s, rounded up.
		"asr": {"openai/asr", "audio_transcription", 67}, // 1m queue + 1.5s request
		// An alias may be swapped to any model of its modality without a
		// new config, so it gets the longest wait among them (chat-c's).
		"zz-chat":  {"openai/zz-chat", "chat", 1565},
		"chat-b":   {"openai/chat-b", "chat", 215},  // 90s queue + 2m request
		"chat-c":   {"openai/chat-c", "chat", 1565}, // 6m default queue (load 5m + 1m) + 20m request
		"ocr-a":    {"openai/ocr-a", "chat", 965},   // 6m default queue + 10m default request
		"embed-a":  {"openai/embed-a", "embedding", 965},
		"rerank-a": {"hosted_vllm/rerank-a", "rerank", 965},
		"whisper":  {"openai/whisper", "audio_transcription", 67},
	}
	var names []string
	for _, e := range cfg.ModelList {
		names = append(names, e.ModelName)
		w, ok := want[e.ModelName]
		p := e.LiteLLMParams
		if !ok || p.Model != w.model || e.ModelInfo.Mode != w.mode || p.Timeout != w.timeout || p.StreamTimeout != w.timeout {
			t.Errorf("%s: model %q mode %q timeout %d/%d, want %+v", e.ModelName, p.Model, e.ModelInfo.Mode, p.Timeout, p.StreamTimeout, w)
		}
		if p.APIBase != "http://gw:9000/v1" || p.APIKey != "none" {
			t.Errorf("%s: api_base %q api_key %q", e.ModelName, p.APIBase, p.APIKey)
		}
	}
	// Aliases sorted, then the models in catalog order.
	if wantNames := []string{"asr", "zz-chat", "chat-b", "chat-c", "ocr-a", "embed-a", "rerank-a", "whisper"}; !slices.Equal(names, wantNames) {
		t.Errorf("model names %v, want %v", names, wantNames)
	}
	// Rendering is deterministic.
	again, err := renderLiteLLM(t, litellmCatalog, "--api-base", "http://gw:9000/v1")
	if err != nil || again != out {
		t.Errorf("second render differs (%v)", err)
	}
}

func TestLiteLLMConfigFixedSettings(t *testing.T) {
	out, err := renderLiteLLM(t, litellmCatalog)
	if err != nil {
		t.Fatalf("litellm-config: %v", err)
	}
	var cfg renderedConfig
	if err := yaml.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	// The client route of the litellm sidecar (mTLS to vramgate:8090).
	if got := cfg.ModelList[0].LiteLLMParams.APIBase; got != "http://127.0.0.1:18090/v1" {
		t.Errorf("default api_base = %q", got)
	}
	checks := []struct {
		section map[string]any
		key     string
		want    any
	}{
		{cfg.LiteLLMSettings, "num_retries", 0},
		{cfg.LiteLLMSettings, "request_timeout", 3600},
		{cfg.LiteLLMSettings, "turn_off_message_logging", true},
		{cfg.LiteLLMSettings, "callbacks", []any{}},
		{cfg.LiteLLMSettings, "drop_params", true},
		{cfg.RouterSettings, "num_retries", 0},
		{cfg.RouterSettings, "disable_cooldowns", true},
		{cfg.GeneralSettings, "master_key", "os.environ/LITELLM_MASTER_KEY"},
		{cfg.GeneralSettings, "database_url", "os.environ/DATABASE_URL"},
		{cfg.GeneralSettings, "store_prompts_in_spend_logs", false},
		{cfg.GeneralSettings, "disable_model_info_refresh", true},
		{cfg.GeneralSettings, "background_health_checks", false},
		{cfg.GeneralSettings, "forward_client_headers_to_llm_api", false},
	}
	for _, c := range checks {
		got, ok := c.section[c.key]
		if !ok || !equalYAML(got, c.want) {
			t.Errorf("%s = %#v, want %#v", c.key, got, c.want)
		}
	}
	if n := len(cfg.LiteLLMSettings) + len(cfg.RouterSettings) + len(cfg.GeneralSettings); n != len(checks) {
		t.Errorf("%d settings rendered, want exactly the %d checked", n, len(checks))
	}
}

// equalYAML compares a decoded YAML value with the wanted one; an empty
// list decodes as []interface{}.
func equalYAML(got, want any) bool {
	if w, ok := want.([]any); ok {
		g, ok := got.([]any)
		return ok && len(g) == len(w)
	}
	return got == want
}

func TestLiteLLMConfigFlags(t *testing.T) {
	for _, extra := range [][]string{
		{"--api-base", ""},
		{"--api-base", "vramgate:8090"},
		{"--api-base", "ftp://vramgate/v1"},
		{"--api-base", "http:///v1"},
		{"--api-base", "http://vramgate:8090/v1?x=1"},
		{"--api-base", "http://vramgate:8090/v1/"},
		{"--api-base", "http://user:secret@vramgate:8090/v1"},
		{"extra"},
	} {
		if _, err := renderLiteLLM(t, litellmCatalog, extra...); !errors.Is(err, errUsage) {
			t.Errorf("%v: err = %v, want errUsage", extra, err)
		}
	}
	if _, err := renderLiteLLM(t, "version: 2\n"); err == nil || errors.Is(err, errUsage) {
		t.Errorf("invalid catalog: err = %v, want a catalog error", err)
	}
}

// TestLiteLLMConfigShippedFilesAreCurrent fails when a catalog changed and
// its rendered LiteLLM config in deploy/compose/litellm/ was not updated.
func TestLiteLLMConfigShippedFilesAreCurrent(t *testing.T) {
	for _, name := range []string{"dev", "prod"} {
		var out bytes.Buffer
		cat := filepath.Join("..", "..", "catalog", name+".yaml")
		if err := run(context.Background(), func() {}, []string{"litellm-config", "--catalog", cat}, &out, discard); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		shipped, err := os.ReadFile(filepath.Join("..", "..", "deploy", "compose", "litellm", name+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(shipped, out.Bytes()) {
			t.Errorf("deploy/compose/litellm/%s.yaml is stale; re-render it with:\n"+
				"  go run ./cmd/vramgate litellm-config --catalog catalog/%[1]s.yaml > deploy/compose/litellm/%[1]s.yaml", name)
		}
	}
}

// pricedCatalog prices two chat models differently, leaves the OCR model
// free, and prices one model of each other modality.
const pricedCatalog = `
version: 1
aliases:
  chat: chat-b
  ocr: ocr-a
  asr: whisper
  document: docling-a
models:
  - id: docling-a
    modality: document
    runtime: docling
    image: example.org/docling@sha256:0000000000000000000000000000000000000000000000000000000000000000
    vram_estimate_mib: 2048
    price: {per_page: 0.005}
  - id: chat-b
    modality: chat
    runtime: llamacpp
    image: example.org/llama@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/chat-b, revision: 0000000000000000000000000000000000000000, include: [b.gguf]}
    vram_estimate_mib: 1024
    price: {input_per_mtok: 0.15, output_per_mtok: 0.6}
  - id: chat-c
    modality: chat
    runtime: llamacpp
    image: example.org/llama@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/chat-c, revision: 0000000000000000000000000000000000000000, include: [c.gguf]}
    vram_estimate_mib: 1024
    price: {input_per_mtok: 1, output_per_mtok: 0.5}
  - id: ocr-a
    modality: ocr
    runtime: llamacpp
    image: example.org/llama@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/ocr-a, revision: 0000000000000000000000000000000000000000, include: [a.gguf, mmproj-a.gguf]}
    vram_estimate_mib: 1024
  - id: embed-a
    modality: embed
    runtime: tei
    image: example.org/tei@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/embed-a, revision: 0000000000000000000000000000000000000000}
    vram_estimate_mib: 512
    price: {input_per_mtok: 0.02}
  - id: rerank-a
    modality: rerank
    runtime: tei
    image: example.org/tei@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/rerank-a, revision: 0000000000000000000000000000000000000000}
    vram_estimate_mib: 512
    price: {per_query: 0.001}
  - id: whisper
    modality: asr
    runtime: speaches
    image: example.org/speaches@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/whisper, revision: 0000000000000000000000000000000000000000, include: [README.md, model.bin]}
    vram_estimate_mib: 512
    price: {per_audio_second: 0.0001}
`

func TestLiteLLMConfigPrices(t *testing.T) {
	out, err := renderLiteLLM(t, pricedCatalog)
	if err != nil {
		t.Fatalf("litellm-config: %v", err)
	}
	var cfg struct {
		ModelList []struct {
			ModelName string         `yaml:"model_name"`
			ModelInfo map[string]any `yaml:"model_info"`
		} `yaml:"model_list"`
	}
	if err := yaml.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]any{
		// An alias may be swapped to any model of its modality without a
		// new config, so it costs the most of any of them, per field.
		"chat":     {"mode": "chat", "input_cost_per_token": 0.000001, "output_cost_per_token": 0.0000006},
		"chat-b":   {"mode": "chat", "input_cost_per_token": 0.00000015, "output_cost_per_token": 0.0000006},
		"chat-c":   {"mode": "chat", "input_cost_per_token": 0.000001, "output_cost_per_token": 0.0000005},
		"ocr":      {"mode": "chat"},
		"ocr-a":    {"mode": "chat"},
		"embed-a":  {"mode": "embedding", "input_cost_per_token": 0.00000002},
		"rerank-a": {"mode": "rerank", "input_cost_per_query": 0.001},
		"asr":      {"mode": "audio_transcription", "input_cost_per_second": 0.0001},
		"whisper":  {"mode": "audio_transcription", "input_cost_per_second": 0.0001},
		// LiteLLM's /v1/ocr charges model_info.ocr_cost_per_page per page.
		"document":  {"mode": "ocr", "ocr_cost_per_page": 0.005},
		"docling-a": {"mode": "ocr", "ocr_cost_per_page": 0.005},
	}
	for _, e := range cfg.ModelList {
		delete(e.ModelInfo, "provider") // TestLiteLLMConfigContext
		delete(e.ModelInfo, "region")
		if w := want[e.ModelName]; !maps.Equal(e.ModelInfo, w) {
			t.Errorf("%s: model_info %v, want %v", e.ModelName, e.ModelInfo, w)
		}
	}
	if len(cfg.ModelList) != len(want) {
		t.Errorf("%d models rendered, want %d", len(cfg.ModelList), len(want))
	}
	// LiteLLM reads its config with PyYAML, which takes 1.5e-07 for a
	// string (YAML 1.1 floats need a dot): prices are plain decimals.
	for _, line := range []string{"input_cost_per_token: 0.00000015", "output_cost_per_token: 0.0000006", "input_cost_per_token: 0.00000002"} {
		if !strings.Contains(out, line) {
			t.Errorf("output lacks %q:\n%s", line, out)
		}
	}
	if strings.Contains(out, "e-0") {
		t.Errorf("output has a float in exponent form:\n%s", out)
	}
}

// contextCatalog gives two chat models different context sizes, one an
// output size only, and an embedding model its input size.
const contextCatalog = `
version: 1
aliases:
  chat: chat-b
  embed: embed-a
models:
  - id: chat-b
    modality: chat
    runtime: llamacpp
    image: example.org/llama@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/chat-b, revision: 0000000000000000000000000000000000000000, include: [b.gguf]}
    vram_estimate_mib: 1024
    args: [--ctx-size, "8192"]
    max_input_tokens: 6144
    max_output_tokens: 2048
  - id: chat-c
    modality: chat
    runtime: vllm
    image: example.org/vllm@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/chat-c, revision: 0000000000000000000000000000000000000000}
    vram_estimate_mib: 1024
    args: [--max-model-len, "32768"]
    max_input_tokens: 24576
    max_output_tokens: 1024
  - id: chat-d
    modality: chat
    runtime: llamacpp
    image: example.org/llama@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/chat-d, revision: 0000000000000000000000000000000000000000, include: [d.gguf]}
    vram_estimate_mib: 1024
  - id: embed-a
    modality: embed
    runtime: tei
    image: example.org/tei@sha256:0000000000000000000000000000000000000000000000000000000000000000
    source: {repo: org/embed-a, revision: 0000000000000000000000000000000000000000}
    vram_estimate_mib: 512
    max_input_tokens: 8192
`

// TestLiteLLMConfigDocument: LiteLLM's /v1/ocr forwards only to its OCR
// providers; mistral/ POSTs {api_base}/ocr with the model name after the
// prefix, which is what the orchestrator's /v1/ocr takes.
func TestLiteLLMConfigDocument(t *testing.T) {
	out, err := renderLiteLLM(t, pricedCatalog, "--api-base", "http://gw:9000/v1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"model: mistral/document\n      api_base: http://gw:9000/v1", "model: mistral/docling-a\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestLiteLLMConfigContext(t *testing.T) {
	out, err := renderLiteLLM(t, contextCatalog)
	if err != nil {
		t.Fatalf("litellm-config: %v", err)
	}
	var cfg struct {
		ModelList []struct {
			ModelName string         `yaml:"model_name"`
			ModelInfo map[string]any `yaml:"model_info"`
		} `yaml:"model_list"`
	}
	if err := yaml.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]any{
		// An alias may be swapped to any model of its modality: it gets the
		// smallest sizes that any of them sets.
		"chat":    {"mode": "chat", "provider": "llamacpp", "region": "on-premise", "max_input_tokens": 6144, "max_output_tokens": 1024},
		"embed":   {"mode": "embedding", "provider": "tei", "region": "on-premise", "max_input_tokens": 8192},
		"chat-b":  {"mode": "chat", "provider": "llamacpp", "region": "on-premise", "max_input_tokens": 6144, "max_output_tokens": 2048},
		"chat-c":  {"mode": "chat", "provider": "vllm", "region": "on-premise", "max_input_tokens": 24576, "max_output_tokens": 1024},
		"chat-d":  {"mode": "chat", "provider": "llamacpp", "region": "on-premise"},
		"embed-a": {"mode": "embedding", "provider": "tei", "region": "on-premise", "max_input_tokens": 8192},
	}
	for _, e := range cfg.ModelList {
		if w := want[e.ModelName]; !maps.Equal(e.ModelInfo, w) {
			t.Errorf("%s: model_info %v, want %v", e.ModelName, e.ModelInfo, w)
		}
	}
	if len(cfg.ModelList) != len(want) {
		t.Errorf("%d models rendered, want %d", len(cfg.ModelList), len(want))
	}
}

func TestLiteLLMConfigHeader(t *testing.T) {
	out, err := renderLiteLLM(t, litellmCatalog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "# Generated by vramgate litellm-config") {
		t.Errorf("output starts with %q, want the generated-file header", strings.SplitN(out, "\n", 2)[0])
	}
}
