package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testKey = "sk-bench-secret-4711"

// sse serves a streamed chat completion: the deltas delay apart (the first
// after first), then a usage chunk when tokens > 0, then [DONE].
func sse(first, delay time.Duration, deltas []string, tokens int, got *map[string]any, auth *string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if auth != nil {
			*auth = r.Header.Get("Authorization")
		}
		if got != nil {
			_ = json.NewDecoder(r.Body).Decode(got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		time.Sleep(first)
		for i, d := range deltas {
			if i > 0 {
				time.Sleep(delay)
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", d)
			fl.Flush()
		}
		if tokens > 0 {
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":%d}}\n\n", tokens)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
}

func TestChatTiming(t *testing.T) {
	var body map[string]any
	var auth string
	srv := httptest.NewServer(sse(30*time.Millisecond, 10*time.Millisecond, []string{"a", "b", "c", "d", "e"}, 5, &body, &auth))
	defer srv.Close()
	api := API{Base: srv.URL, Key: testKey}
	tm, err := api.Chat(context.Background(), "chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tm.TTFB < 30*time.Millisecond {
		t.Errorf("TTFB %v, want at least the server's 30ms", tm.TTFB)
	}
	if tm.Tokens != 5 {
		t.Errorf("Tokens %d, want 5 from usage", tm.Tokens)
	}
	if tm.Decode < 20*time.Millisecond || tm.Decode > 60*time.Millisecond {
		t.Errorf("Decode %v, want about 40ms", tm.Decode)
	}
	if tm.Total < tm.TTFB+tm.Decode {
		t.Errorf("Total %v is less than TTFB %v + Decode %v", tm.Total, tm.TTFB, tm.Decode)
	}
	if body["stream"] != true || body["max_tokens"] != float64(128) || body["temperature"] != float64(0) || body["model"] != "chat" {
		t.Errorf("request body %v, want stream true, max_tokens 128, temperature 0, model chat", body)
	}
	if so, _ := body["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Errorf("stream_options %v, want include_usage true", body["stream_options"])
	}
	if auth != "Bearer "+testKey {
		t.Errorf("Authorization %q", auth)
	}
}

func TestChatTimingWithoutUsage(t *testing.T) {
	srv := httptest.NewServer(sse(0, 5*time.Millisecond, []string{"po", "n", "g"}, 0, nil, nil))
	defer srv.Close()
	tm, err := API{Base: srv.URL}.Chat(context.Background(), "chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tm.Tokens != 3 {
		t.Errorf("Tokens %d, want 3 counted from the deltas", tm.Tokens)
	}
	if tm.Decode <= 0 {
		t.Errorf("Decode %v, want the time from the first to the last delta", tm.Decode)
	}
}

func TestChatBrokenStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"po\"}}]}\n\n")
	}))
	defer srv.Close()
	if _, err := (API{Base: srv.URL}).Chat(context.Background(), "chat", nil); err == nil || !strings.Contains(err.Error(), "[DONE]") {
		t.Errorf("a stream without [DONE]: err %v, want one naming [DONE]", err)
	}
}

func TestChatImage(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(sse(0, 0, []string{"x"}, 1, &body, nil))
	defer srv.Close()
	if _, err := (API{Base: srv.URL}).Chat(context.Background(), "ocr", PNG()); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(body["messages"])
	if !strings.Contains(string(raw), `"url":"data:image/png;base64,`) {
		t.Errorf("messages %s lack the image as a data URI", raw)
	}
}

func TestAPIErrorStatus(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"message":"key not allowed to call model chat `+strings.Repeat("x", 400)+`"}}`)
	}))
	defer srv.Close()
	_, err := API{Base: srv.URL, Key: testKey}.Chat(context.Background(), "chat", nil)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusForbidden {
		t.Fatalf("err %v, want a *StatusError with 403", err)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Errorf("the error contains the key: %v", err)
	}
	if len(se.Body) > 300 {
		t.Errorf("body cut to %d bytes, want at most 300", len(se.Body))
	}
	if calls != 1 {
		t.Errorf("%d requests, want 1 (no retry)", calls)
	}
}

func TestEmbedRerankTranscribeDocument(t *testing.T) {
	seen := map[string]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		seen["embed"] = len(req.Input) == 16
		fmt.Fprint(w, `{"data":[]}`)
	})
	mux.HandleFunc("POST /v1/rerank", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string
			Documents []string
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seen["rerank"] = req.Query != "" && len(req.Documents) == 16
		fmt.Fprint(w, `{"results":[]}`)
	})
	mux.HandleFunc("POST /v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		f, _, err := r.FormFile("file")
		if err == nil {
			data, _ := io.ReadAll(f)
			seen["asr"] = len(data) == len(WAV(10)) && r.FormValue("model") == "asr"
		}
		fmt.Fprint(w, `{"text":""}`)
	})
	mux.HandleFunc("POST /v1/ocr", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Document struct {
				Type        string
				DocumentURL string `json:"document_url"`
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seen["document"] = req.Document.Type == "document_url" && strings.HasPrefix(req.Document.DocumentURL, "data:application/pdf;base64,")
		fmt.Fprint(w, `{"pages":[],"usage_info":{"pages_processed":2}}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	api, ctx := API{Base: srv.URL}, context.Background()
	if _, err := api.Embed(ctx, "embed"); err != nil {
		t.Error(err)
	}
	if _, err := api.Rerank(ctx, "rerank"); err != nil {
		t.Error(err)
	}
	if _, err := api.Transcribe(ctx, "asr"); err != nil {
		t.Error(err)
	}
	_, pages, err := api.Document(ctx, "document")
	if err != nil || pages != 2 {
		t.Errorf("Document: %d pages, %v; want 2", pages, err)
	}
	for _, m := range []string{"embed", "rerank", "asr", "document"} {
		if !seen[m] {
			t.Errorf("%s: the request did not have the expected shape", m)
		}
	}
}

func TestAPIErrorRedactsAnEchoedKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":{"message":"invalid key: %s"}}`, r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	_, err := API{Base: srv.URL, Key: testKey}.Embed(context.Background(), "embed")
	if err == nil || strings.Contains(err.Error(), testKey) {
		t.Errorf("err %v: want a 401 without the key the server echoed", err)
	}
}
