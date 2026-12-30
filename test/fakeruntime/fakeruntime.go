// Package fakeruntime is an OpenAI-compatible stand-in for an inference
// server, for tests without a GPU. It reports healthy after a configurable
// load delay, answers chat completions (optionally streamed, with a tool call
// when the request offers tools), completions, embeddings,
// TEI's /rerank, multipart transcriptions and docling-serve's
// /v1/convert/file, sleeps and wakes like vLLM in
// sleep mode, and can be told never to become ready.
package fakeruntime

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Config controls the fake.
type Config struct {
	Name       string        // reported as "model" in responses
	LoadDelay  time.Duration // /health answers 503 until this has passed
	TokenDelay time.Duration // pause between streamed chunks
	FailReady  bool          // never become healthy
	VRAMMiB    int           // simulated GPU memory claim (read by test backends)
	WakeDelay  time.Duration // how long POST /wake_up takes
	// ServedName, if set, is the only model name chat completions accept;
	// any other gets 404, as from vLLM's --served-model-name.
	ServedName string
	// DoclingFail makes /v1/convert/file fail like docling-serve: "pages"
	// with its reasonless 500 (too many pages, a damaged document),
	// "partial" with a partial success.
	DoclingFail string
}

// ParseEnv reads FAKE_LOAD_DELAY, FAKE_TOKEN_DELAY, FAKE_WAKE_DELAY (Go
// durations), FAKE_FAIL_READY (1/true), FAKE_VRAM_MIB, FAKE_SERVED_NAME and
// FAKE_DOCLING_FAIL from KEY=VALUE pairs.
func ParseEnv(env []string) (Config, error) {
	var c Config
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		var err error
		switch k {
		case "FAKE_LOAD_DELAY":
			c.LoadDelay, err = time.ParseDuration(v)
		case "FAKE_TOKEN_DELAY":
			c.TokenDelay, err = time.ParseDuration(v)
		case "FAKE_FAIL_READY":
			c.FailReady, err = strconv.ParseBool(v)
		case "FAKE_VRAM_MIB":
			c.VRAMMiB, err = strconv.Atoi(v)
		case "FAKE_WAKE_DELAY":
			c.WakeDelay, err = time.ParseDuration(v)
		case "FAKE_SERVED_NAME":
			c.ServedName = v
		case "FAKE_DOCLING_FAIL":
			c.DoclingFail = v
		}
		if err != nil {
			return Config{}, fmt.Errorf("fakeruntime: %s: %w", k, err)
		}
	}
	return c, nil
}

// usage is the token count of a response, as llama.cpp, vLLM and TEI
// report it. The fake's are fixed, whatever the request, so that a test
// knows what LiteLLM charges.
type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens"`
}

// completionUsage is the usage of a (chat) completion: "pong" is one token.
var completionUsage = usage{PromptTokens: 10, CompletionTokens: 1, TotalTokens: 11}

// New returns the fake's HTTP handler; its load delay starts now.
func New(c Config) http.Handler {
	start := time.Now()
	var asleep atomic.Bool
	mux := http.NewServeMux()
	// The sleep-mode endpoints of vLLM (dev mode). While asleep, /health stays
	// 200 and inference requests fail: the scheduler must never send any.
	mux.HandleFunc("POST /sleep", func(w http.ResponseWriter, _ *http.Request) {
		asleep.Store(true)
		writeJSON(w, map[string]any{"status": "sleeping", "level": 1})
	})
	mux.HandleFunc("POST /wake_up", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(c.WakeDelay):
		case <-r.Context().Done():
			return
		}
		asleep.Store(false)
		writeJSON(w, map[string]any{"status": "awake", "tags": nil})
	})
	mux.HandleFunc("GET /is_sleeping", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]bool{"is_sleeping": asleep.Load()})
	})
	awake := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if asleep.Load() {
				http.Error(w, "asleep", http.StatusServiceUnavailable)
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		if c.FailReady || time.Since(start) < c.LoadDelay {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/chat/completions", awake(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
			Tools  []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if c.ServedName != "" && req.Model != c.ServedName {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "error", "type": "NotFoundError", "code": http.StatusNotFound,
				"message": fmt.Sprintf("The model `%s` does not exist.", req.Model),
			})
			return
		}
		if len(req.Tools) > 0 {
			toolCall(w, r, c, req.Tools[0].Function.Name, req.Stream)
			return
		}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "chat.completion", "model": c.Name,
				"choices": []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": "pong"}, "finish_reason": "stop"}},
				"usage":   completionUsage,
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, tok := range []string{"po", "n", "g"} {
			chunk, _ := json.Marshal(map[string]any{
				"object": "chat.completion.chunk", "model": c.Name,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": tok}}},
			})
			fmt.Fprintf(w, "data: %s\n\n", chunk)
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-time.After(c.TokenDelay):
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	mux.HandleFunc("POST /v1/completions", awake(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"object": "text_completion", "model": c.Name,
			"choices": []any{map[string]any{"index": 0, "text": "pong", "finish_reason": "stop"}},
			"usage":   completionUsage,
		})
	}))
	mux.HandleFunc("POST /v1/embeddings", awake(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"object": "list", "model": c.Name,
			"data":  []any{map[string]any{"object": "embedding", "index": 0, "embedding": []float64{0.1, 0.2, 0.3}}},
			"usage": usage{PromptTokens: 4, TotalTokens: 4},
		})
	}))
	mux.HandleFunc("POST /rerank", awake(rerank))
	mux.HandleFunc("POST /v1/audio/transcriptions", awake(transcribe))
	mux.HandleFunc("POST /v1/convert/file", awake(func(w http.ResponseWriter, r *http.Request) { convertFile(w, r, c) }))
	return mux
}

// toolArguments are the fake's arguments for any tool.
const toolArguments = `{"city":"Vienna"}`

// toolCall answers a chat completion that offers tools by calling the first
// one with toolArguments, as llama.cpp (--jinja) and vLLM (a tool-call
// parser) do: no content, finish_reason tool_calls. Streamed, the name
// comes first and the arguments in two pieces.
func toolCall(w http.ResponseWriter, r *http.Request, c Config, name string, stream bool) {
	const id = "call_fake0"
	if !stream {
		writeJSON(w, map[string]any{
			"object": "chat.completion", "model": c.Name,
			"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]string{"name": name, "arguments": toolArguments}}},
			}}},
			"usage": completionUsage,
		})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	half := len(toolArguments) / 2
	deltas := []map[string]any{
		{"index": 0, "id": id, "type": "function", "function": map[string]string{"name": name, "arguments": ""}},
		{"index": 0, "function": map[string]string{"arguments": toolArguments[:half]}},
		{"index": 0, "function": map[string]string{"arguments": toolArguments[half:]}},
	}
	for i, d := range deltas {
		choice := map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{d}}}
		if i == 0 {
			choice["delta"].(map[string]any)["role"] = "assistant"
		}
		chunk, _ := json.Marshal(map[string]any{"object": "chat.completion.chunk", "model": c.Name, "choices": []any{choice}})
		fmt.Fprintf(w, "data: %s\n\n", chunk)
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-time.After(c.TokenDelay):
		case <-r.Context().Done():
			return
		}
	}
	last, _ := json.Marshal(map[string]any{"object": "chat.completion.chunk", "model": c.Name,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", last)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// rerank answers like TEI's /rerank: an array of {index, score}, best first.
// The score is the share of query words found in the text.
func rerank(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query string   `json:"query"`
		Texts []string `json:"texts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Query == "" || len(req.Texts) == 0 {
		http.Error(w, `{"error":"query and texts are required"}`, http.StatusUnprocessableEntity)
		return
	}
	type rank struct {
		Index int     `json:"index"`
		Score float64 `json:"score"`
	}
	words := strings.Fields(strings.ToLower(req.Query))
	ranks := make([]rank, len(req.Texts))
	for i, text := range req.Texts {
		found := 0
		for _, word := range words {
			if slices.Contains(strings.Fields(strings.ToLower(text)), word) {
				found++
			}
		}
		ranks[i] = rank{Index: i, Score: float64(found) / float64(len(words))}
	}
	slices.SortStableFunc(ranks, func(a, b rank) int { return cmp.Compare(b.Score, a.Score) })
	writeJSON(w, ranks)
}

// transcribe answers a multipart transcription with the size and name of
// the uploaded file and the model field it got.
func transcribe(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, "multipart/form-data required", http.StatusBadRequest)
		return
	}
	f, fh, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "file required", http.StatusBadRequest)
		return
	}
	defer f.Close()
	n, _ := io.Copy(io.Discard, f)
	writeJSON(w, map[string]string{"text": fmt.Sprintf("%d bytes of %s for %s", n, fh.Filename, r.FormValue("model"))})
}
