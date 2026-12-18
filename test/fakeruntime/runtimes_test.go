package fakeruntime

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func post(t *testing.T, url, contentType, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, contentType, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func isSleeping(t *testing.T, url string) bool {
	t.Helper()
	resp, err := http.Get(url + "/is_sleeping")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct {
		IsSleeping bool `json:"is_sleeping"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	return got.IsSleeping
}

func TestParseWakeDelay(t *testing.T) {
	c, err := ParseEnv([]string{"FAKE_WAKE_DELAY=20ms"})
	if err != nil || c.WakeDelay != 20*time.Millisecond {
		t.Fatalf("config = %+v, %v", c, err)
	}
}

func TestSleepAndWake(t *testing.T) {
	srv := httptest.NewServer(New(Config{Name: "m1", WakeDelay: 20 * time.Millisecond}))
	defer srv.Close()
	if isSleeping(t, srv.URL) {
		t.Fatal("asleep after start")
	}
	if code, body := post(t, srv.URL+"/sleep?level=1", "", ""); code != http.StatusOK || !strings.Contains(body, "sleeping") {
		t.Fatalf("sleep: %d %s", code, body)
	}
	if !isSleeping(t, srv.URL) || healthStatus(t, srv.URL) != http.StatusOK {
		t.Fatal("not asleep, or unhealthy while asleep (vLLM stays healthy)")
	}
	// A request to a sleeping runtime is a scheduler bug: it fails.
	if code, _ := post(t, srv.URL+"/v1/chat/completions", "application/json", `{"model":"x"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("chat while asleep: %d, want 503", code)
	}
	start := time.Now()
	if code, body := post(t, srv.URL+"/wake_up", "", ""); code != http.StatusOK || !strings.Contains(body, "awake") {
		t.Fatalf("wake_up: %d %s", code, body)
	}
	if time.Since(start) < 20*time.Millisecond || isSleeping(t, srv.URL) {
		t.Fatal("wake_up did not take the wake delay, or the runtime is still asleep")
	}
	if code, _ := post(t, srv.URL+"/v1/chat/completions", "application/json", `{"model":"x"}`); code != http.StatusOK {
		t.Fatalf("chat after waking: %d", code)
	}
}

func TestRerank(t *testing.T) {
	srv := httptest.NewServer(New(Config{Name: "m1"}))
	defer srv.Close()
	code, body := post(t, srv.URL+"/rerank", "application/json",
		`{"query":"capital of france","texts":["berlin is in germany","paris is the capital of france","france"],"raw_scores":false}`)
	if code != http.StatusOK {
		t.Fatalf("rerank: %d %s", code, body)
	}
	var ranks []struct {
		Index int     `json:"index"`
		Score float64 `json:"score"`
	}
	if err := json.Unmarshal([]byte(body), &ranks); err != nil {
		t.Fatalf("rerank response %s: %v", body, err)
	}
	if len(ranks) != 3 || ranks[0].Index != 1 || ranks[1].Index != 2 || ranks[0].Score <= ranks[1].Score {
		t.Fatalf("ranks = %+v, want 1 then 2, sorted by score", ranks)
	}
	if code, _ := post(t, srv.URL+"/rerank", "application/json", `{"query":"x"}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("rerank without texts: %d, want 422 like TEI", code)
	}
}

func TestTranscription(t *testing.T) {
	srv := httptest.NewServer(New(Config{Name: "m1"}))
	defer srv.Close()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "hello.wav")
	_, _ = fw.Write(make([]byte, 1234))
	_ = mw.WriteField("model", "Systran/faster-whisper-small")
	_ = mw.Close()
	code, body := post(t, srv.URL+"/v1/audio/transcriptions", mw.FormDataContentType(), buf.String())
	if code != http.StatusOK || body != `{"text":"1234 bytes of hello.wav for Systran/faster-whisper-small"}`+"\n" {
		t.Fatalf("transcription: %d %q", code, body)
	}
	if code, _ := post(t, srv.URL+"/v1/audio/transcriptions", "application/json", `{"model":"x"}`); code != http.StatusBadRequest {
		t.Fatalf("JSON transcription: %d, want 400", code)
	}
}

func TestServedNameRejectsOtherModels(t *testing.T) {
	c, err := ParseEnv([]string{"FAKE_SERVED_NAME=qwen"})
	if err != nil || c.ServedName != "qwen" {
		t.Fatalf("config = %+v, %v", c, err)
	}
	srv := httptest.NewServer(New(Config{Name: "qwen", ServedName: "qwen"}))
	defer srv.Close()
	// vLLM answers 404 for any model but its --served-model-name.
	for _, body := range []string{`{"model":"chat"}`, `{"model":"chat","stream":true}`, `{}`} {
		if code, got := post(t, srv.URL+"/v1/chat/completions", "application/json", body); code != http.StatusNotFound {
			t.Errorf("%s: %d %s, want 404", body, code, got)
		}
	}
	if code, got := post(t, srv.URL+"/v1/chat/completions", "application/json", `{"model":"qwen"}`); code != http.StatusOK {
		t.Fatalf("served name: %d %s", code, got)
	}
}
