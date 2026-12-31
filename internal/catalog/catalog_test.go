package catalog

import (
	"math"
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

// docling turns the catalog's model into a docling document model, then
// applies mutate.
func docling(mutate func(*Model)) func(*Catalog) {
	return func(c *Catalog) {
		m := &c.Models[0]
		m.Runtime, m.Modality, m.Source = "docling", ModalityDocument, Source{}
		m.Image = "quay.io/docling-project/docling-serve-cu128:v1.39.0@sha256:" + strings.Repeat("c", 64)
		mutate(m)
	}
}

func TestRevision(t *testing.T) {
	m := validModel()
	if got := m.Revision(); got != strings.Repeat("b", 40) {
		t.Errorf("revision of a store model: %q", got)
	}
	if m.InImage() {
		t.Error("a llamacpp model is in its image")
	}
	c := &Catalog{Version: 1, Models: []Model{m}}
	docling(func(*Model) {})(c)
	d := c.Models[0]
	if !d.InImage() {
		t.Error("a docling model is not in its image")
	}
	if got, want := d.Revision(), "sha256:"+strings.Repeat("c", 64); got != want {
		t.Errorf("revision of an image model: %q, want %q", got, want)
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
		{"llamacpp embed", func(c *Catalog) { c.Models[0].Modality = ModalityEmbed }, `runtime llamacpp serves [chat ocr], not "embed"`},
		{"llamacpp ocr", func(c *Catalog) {
			c.Models[0].Modality = ModalityOCR
			c.Models[0].Source.Include = []string{"m.gguf", "mmproj-m-f16.gguf"}
		}, ""},
		{"ocr without mmproj", func(c *Catalog) {
			c.Models[0].Modality = ModalityOCR
			c.Models[0].Source.Include = []string{"m.gguf"}
		}, "exactly one mmproj*.gguf"},
		{"ocr with two mmproj", func(c *Catalog) {
			c.Models[0].Modality = ModalityOCR
			c.Models[0].Source.Include = []string{"m.gguf", "mmproj-a.gguf", "sub/mmproj-b.gguf"}
		}, "exactly one mmproj*.gguf"},
		{"tei embed", func(c *Catalog) { c.Models[0].Runtime, c.Models[0].Modality = "tei", ModalityEmbed }, ""},
		{"tei rerank", func(c *Catalog) { c.Models[0].Runtime, c.Models[0].Modality = "tei", ModalityRerank }, ""},
		{"tei chat", func(c *Catalog) { c.Models[0].Runtime = "tei" }, `runtime tei serves [embed rerank], not "chat"`},
		{"speaches asr", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "speaches", ModalityASR
			c.Models[0].Source.Include = []string{"README.md", "model.bin"}
		}, ""},
		{"speaches without readme", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "speaches", ModalityASR
			c.Models[0].Source.Include = []string{"model.bin"}
		}, "include must contain README.md"},
		{"speaches embed", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "speaches", ModalityEmbed
			c.Models[0].Source.Include = []string{"README.md"}
		}, `runtime speaches serves [asr], not "embed"`},
		{"vllm ocr", func(c *Catalog) { c.Models[0].Runtime, c.Models[0].Modality = "vllm", ModalityOCR }, ""},
		{"vllm rerank", func(c *Catalog) { c.Models[0].Runtime, c.Models[0].Modality = "vllm", ModalityRerank }, `runtime vllm serves [chat ocr], not "rerank"`},
		{"vllm standby", func(c *Catalog) { c.Models[0].Runtime, c.Models[0].StandbyMiB = "vllm", 256 }, ""},
		{"standby on llamacpp", func(c *Catalog) { c.Models[0].StandbyMiB = 256 }, "standby_mib: runtime llamacpp has no standby"},
		{"negative standby", func(c *Catalog) { c.Models[0].Runtime, c.Models[0].StandbyMiB = "vllm", -1 }, "standby_mib must be positive"},
		{"memory_mib", func(c *Catalog) { c.Models[0].MemoryMiB = 40960 }, ""},
		{"memory_mib at the maximum", func(c *Catalog) { c.Models[0].MemoryMiB = maxMemoryMiB }, ""},
		{"negative memory_mib", func(c *Catalog) { c.Models[0].MemoryMiB = -1 }, "memory_mib must be positive"},
		{"memory_mib too large", func(c *Catalog) { c.Models[0].MemoryMiB = maxMemoryMiB + 1 }, "memory_mib (1048577) must be at most 1048576"},
		{"standby not below estimate", func(c *Catalog) { c.Models[0].Runtime, c.Models[0].StandbyMiB = "vllm", 1024 }, "standby_mib (1024) must be less than vram_estimate_mib (1024)"},
		{"context sizes", func(c *Catalog) {
			c.Models[0].Args = []string{"--ctx-size", "4096"}
			c.Models[0].MaxInputTokens, c.Models[0].MaxOutputTokens = 3072, 1024
		}, ""},
		{"context sizes with -c", func(c *Catalog) {
			c.Models[0].Args = []string{"-c", "4096"}
			c.Models[0].MaxInputTokens, c.Models[0].MaxOutputTokens = 3072, 1025
		}, "max_input_tokens + max_output_tokens (4097) exceed the runtime's context of 4096 tokens (-c)"},
		{"context sizes with --ctx-size=", func(c *Catalog) {
			c.Models[0].Args = []string{"--ctx-size=2048"}
			c.Models[0].MaxInputTokens = 4096
		}, "max_input_tokens + max_output_tokens (4096) exceed the runtime's context of 2048 tokens (--ctx-size)"},
		{"vllm context", func(c *Catalog) {
			c.Models[0].Runtime = "vllm"
			c.Models[0].Args = []string{"--max-model-len", "32768"}
			c.Models[0].MaxInputTokens, c.Models[0].MaxOutputTokens = 24576, 8193
		}, "exceed the runtime's context of 32768 tokens (--max-model-len)"},
		{"context without a context flag", func(c *Catalog) { c.Models[0].MaxInputTokens = 1 << 20 }, ""},
		{"negative context", func(c *Catalog) { c.Models[0].MaxOutputTokens = -1 }, "max_input_tokens and max_output_tokens must not be negative"},
		{"embed input context", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "tei", ModalityEmbed
			c.Models[0].MaxInputTokens = 8192
		}, ""},
		{"embed output tokens", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "tei", ModalityEmbed
			c.Models[0].MaxOutputTokens = 10
		}, `max_output_tokens applies to chat and ocr models, not "embed"`},
		{"asr input tokens", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "speaches", ModalityASR
			c.Models[0].Source.Include = []string{"README.md"}
			c.Models[0].MaxInputTokens = 10
		}, `max_input_tokens does not apply to "asr" models`},
		{"chat price", func(c *Catalog) { c.Models[0].Price = Price{InputPerMTok: 0.1, OutputPerMTok: 0.4} }, ""},
		{"negative price", func(c *Catalog) { c.Models[0].Price.OutputPerMTok = -1 }, "price.output_per_mtok must be a finite number of at least 0"},
		{"infinite price", func(c *Catalog) { c.Models[0].Price.InputPerMTok = math.Inf(1) }, "price.input_per_mtok must be a finite number of at least 0"},
		{"NaN price", func(c *Catalog) { c.Models[0].Price.InputPerMTok = math.NaN() }, "price.input_per_mtok must be a finite number of at least 0"},
		{"chat per query", func(c *Catalog) { c.Models[0].Price.PerQuery = 0.01 }, `price.per_query does not apply to modality "chat" (it has input_per_mtok, output_per_mtok)`},
		{"embed price", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "tei", ModalityEmbed
			c.Models[0].Price.InputPerMTok = 0.02
		}, ""},
		{"embed output price", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "tei", ModalityEmbed
			c.Models[0].Price.OutputPerMTok = 0.02
		}, `price.output_per_mtok does not apply to modality "embed" (it has input_per_mtok)`},
		{"rerank price", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "tei", ModalityRerank
			c.Models[0].Price.PerQuery = 0.001
		}, ""},
		{"rerank token price", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "tei", ModalityRerank
			c.Models[0].Price.InputPerMTok = 0.02
		}, `price.input_per_mtok does not apply to modality "rerank" (it has per_query)`},
		{"asr price", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "speaches", ModalityASR
			c.Models[0].Source.Include = []string{"README.md"}
			c.Models[0].Price.PerAudioSecond = 0.0001
		}, ""},
		{"asr token price", func(c *Catalog) {
			c.Models[0].Runtime, c.Models[0].Modality = "speaches", ModalityASR
			c.Models[0].Source.Include = []string{"README.md"}
			c.Models[0].Price.OutputPerMTok = 1
		}, `price.output_per_mtok does not apply to modality "asr" (it has per_audio_second)`},
		{"docling document", docling(func(*Model) {}), ""},
		{"docling with source", docling(func(m *Model) {
			m.Source = Source{Repo: "ds4sd/docling-models", Revision: strings.Repeat("b", 40)}
		}), "docling keeps its weights in its image; remove source"},
		{"docling with include only", docling(func(m *Model) { m.Source.Include = []string{"*"} }), "remove source"},
		{"no source elsewhere", func(c *Catalog) { c.Models[0].Source = Source{} }, "source.repo"},
		{"llamacpp document", func(c *Catalog) { c.Models[0].Modality = ModalityDocument }, `runtime llamacpp serves [chat ocr], not "document"`},
		{"docling chat", docling(func(m *Model) { m.Modality = ModalityChat }), `runtime docling serves [document], not "chat"`},
		{"document per page", docling(func(m *Model) { m.Price.PerPage = 0.005 }), ""},
		{"chat per page", func(c *Catalog) { c.Models[0].Price.PerPage = 1 }, `price.per_page does not apply to modality "chat"`},
		{"document token price", docling(func(m *Model) { m.Price.InputPerMTok = 1 }), `price.input_per_mtok does not apply to modality "document" (it has per_page)`},
		{"docling setting", docling(func(m *Model) {
			m.Args = []string{"DOCLING_SERVE_ENG_LOC_NUM_WORKERS=2", "DOCLING_SERVE_OCR_BATCH_SIZE=8"}
		}), ""},
		{"docling security setting", docling(func(m *Model) { m.Args = []string{"DOCLING_SERVE_ENABLE_REMOTE_SERVICES=true"} }),
			`arg "DOCLING_SERVE_ENABLE_REMOTE_SERVICES=true": docling takes only`},
		{"docling flag", docling(func(m *Model) { m.Args = []string{"--workers=4"} }), "docling takes only"},
		{"docling empty setting", docling(func(m *Model) { m.Args = []string{"DOCLING_SERVE_OCR_BATCH_SIZE="} }), "docling takes only"},
		{"document max tokens", docling(func(m *Model) { m.MaxInputTokens = 10 }), `max_input_tokens does not apply to "document" models`},
		{"document max output", docling(func(m *Model) { m.MaxOutputTokens = 10 }), "max_output_tokens applies to chat and ocr models"},
		{"document standby", docling(func(m *Model) { m.StandbyMiB = 10 }), "runtime docling has no standby"},
		{"bad compute", func(c *Catalog) { c.Models[0].Compute = "sm_75" }, "models[0] (qwen-chat): compute:"},
		{"empty compute range", func(c *Catalog) { c.Models[0].Compute = "12.0-7.5" }, "compute:"},
		{"compute", func(c *Catalog) { c.Models[0].Compute = "7.5-12.0" }, ""},
		{"gpu", func(c *Catalog) { c.GPU = &GPU{Name: "x", Compute: "7.5", VRAMMiB: 6144} }, ""},
		{"gpu bad compute", func(c *Catalog) { c.GPU = &GPU{Compute: "x", VRAMMiB: 6144} }, "gpu.compute"},
		{"gpu range compute", func(c *Catalog) { c.GPU = &GPU{Compute: "7.5+", VRAMMiB: 6144} }, "gpu.compute"},
		{"gpu zero vram", func(c *Catalog) { c.GPU = &GPU{Compute: "7.5"} }, "gpu.vram_mib"},
		{"ocr per audio second", func(c *Catalog) {
			c.Models[0].Modality = ModalityOCR
			c.Models[0].Source.Include = []string{"m.gguf", "mmproj-m-f16.gguf"}
			c.Models[0].Price.PerAudioSecond = 1
		}, `price.per_audio_second does not apply to modality "ocr"`},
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

func TestParseMemoryMiB(t *testing.T) {
	c, err := Parse([]byte(validYAML + "    memory_mib: 40960\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if m, _ := c.Get("qwen-chat"); m.MemoryMiB != 40960 {
		t.Errorf("MemoryMiB = %d, want 40960", m.MemoryMiB)
	}
}

func TestParsePrice(t *testing.T) {
	c, err := Parse([]byte(validYAML + "    price: {input_per_mtok: 0.15, output_per_mtok: 0.6}\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if m, _ := c.Get("qwen-chat"); m.Price != (Price{InputPerMTok: 0.15, OutputPerMTok: 0.6}) {
		t.Errorf("Price = %+v", m.Price)
	}
	if _, err := Parse([]byte(validYAML + "    price: {per_token: 1}\n")); err == nil || !strings.Contains(err.Error(), "per_token") {
		t.Errorf("unknown price field: err = %v", err)
	}
}

func TestParseStandby(t *testing.T) {
	y := strings.Replace(validYAML, "runtime: llamacpp", "runtime: vllm", 1) + "    standby_mib: 300\n"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if m, _ := c.Get("qwen-chat"); m.StandbyMiB != 300 {
		t.Errorf("StandbyMiB = %d, want 300", m.StandbyMiB)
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
	if c.Locked("chat") {
		t.Error("chat is locked without locked_aliases")
	}
	c, err = Parse([]byte(validYAML + "aliases:\n  chat: qwen-chat\nlocked_aliases: [chat]\n"))
	if err != nil || !c.Locked("chat") {
		t.Fatalf("locked_aliases [chat]: locked %v, err %v", err == nil && c.Locked("chat"), err)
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
		"locked unknown alias": {"aliases:\n  chat: qwen-chat\nlocked_aliases: [embed]\n", `locked_aliases: "embed" is not an alias`},
		"locked model id":      {"aliases:\n  chat: qwen-chat\nlocked_aliases: [qwen-chat]\n", `locked_aliases: "qwen-chat" is not an alias`},
		"unknown target":       {"aliases:\n  chat: missing\n", "unknown model"},
		"shadows id":           {"aliases:\n  qwen-chat: qwen-chat\n", "shadows a model id"},
		"invalid name":         {"aliases:\n  Chat!: qwen-chat\n", "invalid name"},
	} {
		if _, err := Parse([]byte(validYAML + tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tt.want)
		}
	}
}

// TestValidIDAndRevision: the checks the store uses to recognize its own
// directory names are the catalog's.
func TestValidIDAndRevision(t *testing.T) {
	for id, want := range map[string]bool{"qwen2.5-0.5b": true, "a": true, "Upper": false, "-x": false, "a@b": false, "": false} {
		if got := ValidID(id); got != want {
			t.Errorf("ValidID(%q) = %v, want %v", id, got, want)
		}
	}
	for rev, want := range map[string]bool{strings.Repeat("a", 40): true, strings.Repeat("a", 39): false, strings.Repeat("A", 40): false, "main": false} {
		if got := ValidRevision(rev); got != want {
			t.Errorf("ValidRevision(%q) = %v, want %v", rev, got, want)
		}
	}
}
