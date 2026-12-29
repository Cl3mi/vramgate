package fakeruntime

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseEnv(t *testing.T) {
	c, err := ParseEnv([]string{"FAKE_LOAD_DELAY=50ms", "FAKE_TOKEN_DELAY=1ms", "FAKE_FAIL_READY=1", "FAKE_VRAM_MIB=900", "OTHER=x"})
	if err != nil {
		t.Fatal(err)
	}
	if c.LoadDelay != 50*time.Millisecond || c.TokenDelay != time.Millisecond || !c.FailReady || c.VRAMMiB != 900 {
		t.Fatalf("config = %+v", c)
	}
	if _, err := ParseEnv([]string{"FAKE_VRAM_MIB=lots"}); err == nil {
		t.Fatal("bad value accepted")
	}
}

func healthStatus(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestHealthWhileLoading(t *testing.T) {
	srv := httptest.NewServer(New(Config{LoadDelay: time.Second}))
	defer srv.Close()
	if s := healthStatus(t, srv.URL); s != http.StatusServiceUnavailable {
		t.Fatalf("health during load = %d", s)
	}
}

func TestHealthAfterLoadDelay(t *testing.T) {
	srv := httptest.NewServer(New(Config{LoadDelay: 20 * time.Millisecond}))
	defer srv.Close()
	deadline := time.Now().Add(5 * time.Second)
	for healthStatus(t, srv.URL) != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("never became healthy")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s := healthStatus(t, srv.URL); s != http.StatusOK {
		t.Fatalf("health after load = %d", s)
	}
}

func TestFailReadyNeverHealthy(t *testing.T) {
	srv := httptest.NewServer(New(Config{FailReady: true}))
	defer srv.Close()
	for range 3 {
		if s := healthStatus(t, srv.URL); s != http.StatusServiceUnavailable {
			t.Fatalf("health = %d, want 503", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestChat(t *testing.T) {
	srv := httptest.NewServer(New(Config{Name: "m1"}))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct {
		Model string `json:"model"`
		Usage usage  `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || got.Model != "m1" {
		t.Fatalf("model = %q, err = %v", got.Model, err)
	}
	if want := (usage{PromptTokens: 10, CompletionTokens: 1, TotalTokens: 11}); got.Usage != want {
		t.Errorf("usage = %+v, want %+v", got.Usage, want)
	}
}

func TestStreamFlushesChunksAsPaced(t *testing.T) {
	const delay = 150 * time.Millisecond
	srv := httptest.NewServer(New(Config{Name: "m1", TokenDelay: delay}))
	defer srv.Close()
	start := time.Now()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"x","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}
	r := bufio.NewReader(resp.Body)
	var chunks int
	var firstAt, lastAt time.Duration
	var done bool
	for {
		line, err := r.ReadString('\n')
		if line = strings.TrimSpace(line); line != "" {
			payload, ok := strings.CutPrefix(line, "data: ")
			switch {
			case !ok:
				t.Fatalf("unexpected line %q", line)
			case payload == "[DONE]":
				done = true
			default:
				var c struct {
					Model string `json:"model"`
				}
				if jerr := json.Unmarshal([]byte(payload), &c); jerr != nil || c.Model != "m1" {
					t.Fatalf("bad chunk %q: model %q, err %v", payload, c.Model, jerr)
				}
				lastAt = time.Since(start)
				if chunks == 0 {
					firstAt = lastAt
				}
				chunks++
			}
		}
		if err != nil {
			break
		}
	}
	if !done || chunks != 3 {
		t.Fatalf("done = %v, chunks = %d", done, chunks)
	}
	// A buffered stream delivers every chunk at once, so the gap between
	// first and last chunk would be about zero.
	if lastAt-firstAt < delay {
		t.Fatalf("chunks arrived %v apart: stream is not flushed", lastAt-firstAt)
	}
	if total := time.Since(start); total < 2*delay {
		t.Fatalf("stream finished in %v, not paced", total)
	}
}

func TestEmbeddings(t *testing.T) {
	srv := httptest.NewServer(New(Config{Name: "m1"}))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/embeddings", "application/json", strings.NewReader(`{"input":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct {
		Model string `json:"model"`
		Data  []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
		Usage usage `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || got.Model != "m1" || len(got.Data) != 1 || len(got.Data[0].Embedding) != 3 {
		t.Fatalf("status %d, response %+v", resp.StatusCode, got)
	}
	if want := (usage{PromptTokens: 4, TotalTokens: 4}); got.Usage != want {
		t.Errorf("usage = %+v, want %+v", got.Usage, want)
	}
}

func TestCompletions(t *testing.T) {
	srv := httptest.NewServer(New(Config{Name: "m1"}))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/completions", "application/json", strings.NewReader(`{"model":"x","prompt":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var got struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Text string `json:"text"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Object != "text_completion" || got.Model != "m1" || len(got.Choices) != 1 || got.Choices[0].Text != "pong" {
		t.Fatalf("response %+v", got)
	}
}

func TestChatMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(New(Config{}))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{nope`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}
