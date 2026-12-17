package catalog

import (
	"strings"
	"testing"
	"time"
)

const validYAML = `
version: 1
models:
  - id: qwen-chat
    modality: chat
    runtime: llamacpp
    image: ghcr.io/ggml-org/llama.cpp:server-cuda@sha256:bd2da299042a1d169a7ca237a2a87b99473ee18829c44900518c62cdcde19772
    source:
      repo: Qwen/Qwen2.5-0.5B-Instruct-GGUF
      revision: 9217f5db79a29953eb74d5343926648285ec7e67
      include: [qwen2.5-0.5b-instruct-q4_k_m.gguf]
    vram_estimate_mib: 1024
    load_timeout: 90s
`

func TestParseValidAppliesDefaults(t *testing.T) {
	c, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	m, ok := c.Get("qwen-chat")
	if !ok {
		t.Fatal("model qwen-chat not found")
	}
	if m.LoadTimeout != 90*time.Second {
		t.Errorf("LoadTimeout = %v, want 90s", m.LoadTimeout)
	}
	if m.RequestTimeout != defaultRequestTimeout {
		t.Errorf("RequestTimeout = %v, want default %v", m.RequestTimeout, defaultRequestTimeout)
	}
	if m.MaxQueue != defaultMaxQueue {
		t.Errorf("MaxQueue = %d, want default %d", m.MaxQueue, defaultMaxQueue)
	}
	if m.AllowPickle {
		t.Error("AllowPickle defaulted to true")
	}
	if _, ok := c.Get("missing"); ok {
		t.Error("Get(missing) reported ok")
	}
}

func TestParseRejectsUnknownFields(t *testing.T) {
	_, err := Parse([]byte(validYAML + "    unexpected: true\n"))
	if err == nil || !strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("err = %v, want unknown-field error", err)
	}
}

func TestParseRejectsTrailingDocumentsAndEmpty(t *testing.T) {
	_, err := Parse([]byte(validYAML + "---\nversion: 1\n"))
	if err == nil || !strings.Contains(err.Error(), "multiple YAML documents") {
		t.Fatalf("err = %v, want multiple-documents error", err)
	}
	_, err = Parse([]byte(""))
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("err = %v, want empty error", err)
	}
}

func validModel() Model {
	return Model{
		ID:              "qwen-chat",
		Modality:        ModalityChat,
		Runtime:         "llamacpp",
		Image:           "ghcr.io/ggml-org/llama.cpp:server-cuda@sha256:" + strings.Repeat("a", 64),
		Source:          Source{Repo: "Qwen/Qwen2.5-0.5B-Instruct-GGUF", Revision: strings.Repeat("b", 40)},
		VRAMEstimateMiB: 1024,
		LoadTimeout:     time.Minute,
		RequestTimeout:  time.Minute,
		QueueTimeout:    time.Minute,
		MaxQueue:        1,
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Catalog)
		wantErr string
	}{
		{"valid", func(*Catalog) {}, ""},
		{"bad version", func(c *Catalog) { c.Version = 2 }, "unsupported catalog version"},
		{"bad id", func(c *Catalog) { c.Models[0].ID = "Bad ID" }, "invalid id"},
		{"duplicate id", func(c *Catalog) { c.Models = append(c.Models, c.Models[0]) }, "duplicate id"},
		{"unknown modality", func(c *Catalog) { c.Models[0].Modality = "video" }, "unknown modality"},
		{"unknown runtime", func(c *Catalog) { c.Models[0].Runtime = "ollama" }, "unknown runtime"},
		{"image not pinned", func(c *Catalog) { c.Models[0].Image = "ghcr.io/ggml-org/llama.cpp:server-cuda" }, "pinned by digest"},
		{"bad repo", func(c *Catalog) { c.Models[0].Source.Repo = "no-owner" }, "source.repo"},
		{"branch revision", func(c *Catalog) { c.Models[0].Source.Revision = "main" }, "commit SHA"},
		{"zero vram", func(c *Catalog) { c.Models[0].VRAMEstimateMiB = 0 }, "vram_estimate_mib"},
		{"bad include", func(c *Catalog) { c.Models[0].Source.Include = []string{"[a-"} }, "include pattern"},
		{"digest without name", func(c *Catalog) { c.Models[0].Image = "@sha256:" + strings.Repeat("a", 64) }, "pinned by digest"},
		{"zero timeout", func(c *Catalog) { c.Models[0].LoadTimeout = 0 }, "timeouts must be positive"},
		{"zero queue timeout", func(c *Catalog) { c.Models[0].QueueTimeout = 0 }, "timeouts must be positive"},
		{"negative queue timeout", func(c *Catalog) { c.Models[0].QueueTimeout = -time.Second }, "timeouts must be positive"},
		{"queue shorter than load", func(c *Catalog) { c.Models[0].QueueTimeout = time.Second }, "must be at least load_timeout"},
		{"zero queue", func(c *Catalog) { c.Models[0].MaxQueue = 0 }, "max_queue"},
		{"negative queue", func(c *Catalog) { c.Models[0].MaxQueue = -1 }, "max_queue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Catalog{Version: 1, Models: []Model{validModel()}}
			tt.mutate(c)
			err := c.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseAliases(t *testing.T) {
	c, err := Parse([]byte(validYAML + "aliases:\n  chat: qwen-chat\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Aliases["chat"] != "qwen-chat" {
		t.Errorf("Aliases = %v", c.Aliases)
	}
	m, _ := c.Get("qwen-chat")
	if m.QueueTimeout != 90*time.Second+queueSlack {
		t.Errorf("QueueTimeout = %v, want load_timeout + %v", m.QueueTimeout, queueSlack)
	}
}

func TestParseKeepsExplicitQueueTimeout(t *testing.T) {
	c, err := Parse([]byte(validYAML + "    queue_timeout: 10m\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	m, _ := c.Get("qwen-chat")
	if m.QueueTimeout != 10*time.Minute {
		t.Errorf("QueueTimeout = %v, want 10m", m.QueueTimeout)
	}
}

func TestParseRejectsBadAliases(t *testing.T) {
	for name, tt := range map[string]struct{ yaml, want string }{
		"unknown target": {"aliases:\n  chat: missing\n", "unknown model"},
		"shadows id":     {"aliases:\n  qwen-chat: qwen-chat\n", "shadows a model id"},
		"invalid name":   {"aliases:\n  Chat!: qwen-chat\n", "invalid name"},
	} {
		if _, err := Parse([]byte(validYAML + tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tt.want)
		}
	}
}
