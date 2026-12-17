// Package fakeruntime is an OpenAI-compatible stand-in for an inference
// server, for tests without a GPU. It reports healthy after a configurable
// load delay, answers chat completions (optionally streamed) and embeddings,
// and can be told never to become ready.
package fakeruntime

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Config controls the fake.
type Config struct {
	Name       string        // reported as "model" in responses
	LoadDelay  time.Duration // /health answers 503 until this has passed
	TokenDelay time.Duration // pause between streamed chunks
	FailReady  bool          // never become healthy
	VRAMMiB    int           // simulated GPU memory claim (read by test backends)
}

// ParseEnv reads FAKE_LOAD_DELAY, FAKE_TOKEN_DELAY (Go durations),
// FAKE_FAIL_READY (1/true) and FAKE_VRAM_MIB from KEY=VALUE pairs.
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
		}
		if err != nil {
			return Config{}, fmt.Errorf("fakeruntime: %s: %w", k, err)
		}
	}
	return c, nil
}

// New returns the fake's HTTP handler; its load delay starts now.
func New(c Config) http.Handler {
	start := time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		if c.FailReady || time.Since(start) < c.LoadDelay {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "chat.completion", "model": c.Name,
				"choices": []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": "pong"}, "finish_reason": "stop"}},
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
	})
	mux.HandleFunc("POST /v1/embeddings", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list", "model": c.Name,
			"data": []any{map[string]any{"object": "embedding", "index": 0, "embedding": []float64{0.1, 0.2, 0.3}}},
		})
	})
	return mux
}
