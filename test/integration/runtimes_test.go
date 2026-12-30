package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Cl3mi/vramgate/internal/catalog"
)

// sleepy is a chat model on the fake vLLM runtime with a 100 MiB standby.
// Waking takes 200 ms, so requests pile up while it wakes.
func sleepy(id string) catalog.Model {
	m := fakeModel(id, catalog.ModalityChat, "fake-vllm")
	m.StandbyMiB = 100
	m.Args = []string{"FAKE_LOAD_DELAY=50ms", "FAKE_TOKEN_DELAY=10ms", "FAKE_VRAM_MIB=900", "FAKE_WAKE_DELAY=200ms"}
	return m
}

// burst sends each requests from each of clients concurrent clients to
// model and returns how many failed.
func (s *stack) burst(model string, clients, each int) (failed int) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			for range each {
				served, code, err := s.chat(model)
				if err != nil || code != http.StatusOK || served != model {
					s.t.Logf("request to %s: served by %q, code %d, err %v", model, served, code, err)
					mu.Lock()
					failed++
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	return failed
}

func TestStandbyWakesUnderLoadWithoutDroppingRequests(t *testing.T) {
	s := newStackWith(t, 4096, []catalog.Model{sleepy("a")})
	// Load a and release the request before Standby, in that order.
	tgt, err := s.mgr.Ensure(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	tgt.Release()
	if err := s.mgr.Standby(context.Background(), "a"); err != nil {
		t.Fatalf("Standby: %v", err)
	}
	if ph := s.phaseOf("a"); ph != "sleeping" {
		t.Fatalf("a is %s after standby, want sleeping", ph)
	}
	// The first request wakes a; the others queue behind the wake. The fake
	// fails every request that reaches it while asleep.
	if failed := s.burst("a", 8, 5); failed != 0 {
		t.Fatalf("%d of 40 requests failed", failed)
	}
	if n := s.be.startCount(); n != 1 || s.phaseOf("a") != "ready" {
		t.Fatalf("started %d runtimes, a is %s; want a woken, not reloaded", n, s.phaseOf("a"))
	}
}

func TestEvictionPrefersSleepOverUnload(t *testing.T) {
	// Room for one awake model and a standby.
	s := newStackWith(t, 1200, []catalog.Model{sleepy("a"), fakeModel("b", catalog.ModalityChat, "fake")})
	s.mustChat("a")
	s.mustChat("b") // a goes to sleep to make room
	if a, b := s.phaseOf("a"), s.phaseOf("b"); a != "sleeping" || b != "ready" {
		t.Fatalf("a %s, b %s; want a sleeping and b ready", a, b)
	}
	s.mustChat("a") // b cannot sleep: it is unloaded, a wakes
	if a, b := s.phaseOf("a"), s.phaseOf("b"); a != "ready" || b != "idle" {
		t.Fatalf("a %s, b %s; want a ready and b idle", a, b)
	}
	if n := s.be.startCount(); n != 2 {
		t.Fatalf("started %d runtimes, want 2 (a woke instead of reloading)", n)
	}
}

// postJSON sends body to path and decodes the response into out.
func (s *stack) postJSON(path, body string, out any) int {
	s.t.Helper()
	resp, err := http.Post(s.front.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		s.t.Fatalf("POST %s: %d, undecodable body: %v", path, resp.StatusCode, err)
	}
	return resp.StatusCode
}

func TestRerankIsTranslatedForTEI(t *testing.T) {
	s := newStackWith(t, 4096, []catalog.Model{fakeModel("rr", catalog.ModalityRerank, "fake-tei")})
	var got struct {
		Results []struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
			Document       struct {
				Text string `json:"text"`
			} `json:"document"`
		} `json:"results"`
		Model string `json:"model"`
	}
	code := s.postJSON("/v1/rerank", `{"model":"rr","query":"capital of france","top_n":2,"return_documents":true,
		"documents":["berlin is in germany","paris is the capital of france","france"]}`, &got)
	if code != http.StatusOK || got.Model != "rr" || len(got.Results) != 2 {
		t.Fatalf("rerank: %d %+v", code, got)
	}
	if r := got.Results[0]; r.Index != 1 || r.RelevanceScore != 1 || r.Document.Text != "paris is the capital of france" {
		t.Fatalf("best result = %+v, want document 1", r)
	}
	if got.Results[1].Index != 2 {
		t.Fatalf("second result = %+v, want document 2", got.Results[1])
	}
}

// transcribe uploads size bytes of audio for model and returns the status
// and body.
func (s *stack) transcribe(model string, size int) (int, string) {
	s.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "hello.wav")
	if err != nil {
		s.t.Fatal(err)
	}
	_, _ = fw.Write(make([]byte, size))
	_ = mw.WriteField("model", model)
	_ = mw.Close()
	resp, err := http.Post(s.front.URL+"/v1/audio/transcriptions", mw.FormDataContentType(), &buf)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestTranscriptionUpload(t *testing.T) {
	asr := fakeModel("whisper", catalog.ModalityASR, "fake-speaches")
	asr.Source.Repo = "Systran/faster-whisper-small"
	s := newStackWith(t, 4096, []catalog.Model{asr})
	code, body := s.transcribe("whisper", 1234)
	if want := `{"text":"1234 bytes of hello.wav for Systran/faster-whisper-small"}` + "\n"; code != http.StatusOK || body != want {
		t.Fatalf("transcription: %d %q, want %q", code, body, want)
	}
	code, body = s.transcribe("whisper", uploadLimit)
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "request_too_large") {
		t.Fatalf("upload over the limit: %d %s", code, body)
	}
	if n := s.be.startCount(); n != 1 {
		t.Fatalf("started %d runtimes, want 1", n)
	}
}

func TestRouteAndModalityErrors(t *testing.T) {
	asr := fakeModel("whisper", catalog.ModalityASR, "fake-speaches")
	s := newStackWith(t, 4096, []catalog.Model{
		fakeModel("a", catalog.ModalityChat, "fake"), fakeModel("emb", catalog.ModalityEmbed, "fake"), asr,
	})
	for _, tc := range []struct {
		path, body string
		code       int
		errCode    string
	}{
		{"/v1/models/a", `{"model":"a"}`, http.StatusNotFound, "not_found"},
		{"/v1/sleep", `{"model":"a"}`, http.StatusNotFound, "not_found"},
		{"/v1/embeddings", `{"model":"a","input":"x"}`, http.StatusBadRequest, "unsupported_model"},
		{"/v1/chat/completions", `{"model":"emb","messages":[]}`, http.StatusBadRequest, "unsupported_model"},
		{"/v1/audio/transcriptions", `{"model":"whisper"}`, http.StatusBadRequest, "invalid_request"},
	} {
		var got apiError
		code := s.postJSON(tc.path, tc.body, &got)
		if code != tc.code || got.Error.Code != tc.errCode || got.Error.Message == "" {
			t.Errorf("POST %s: %d %+v, want %d %s", tc.path, code, got.Error, tc.code, tc.errCode)
		}
	}
	var emb struct {
		Model string `json:"model"`
	}
	if code := s.postJSON("/v1/embeddings", `{"model":"emb","input":"x"}`, &emb); code != http.StatusOK || emb.Model != "emb" {
		t.Fatalf("embeddings: %d %+v", code, emb)
	}
	if n := s.be.startCount(); n != 1 {
		t.Fatalf("started %d runtimes, want 1: rejected requests must not load models", n)
	}
}

func TestVLLMServesRequestsByAlias(t *testing.T) {
	// vLLM knows the model only by its id (--served-model-name); the fake
	// vLLM answers 404 for any other name, alias included.
	s := newStackWith(t, 4096, []catalog.Model{fakeModel("a", catalog.ModalityChat, "fake-vllm")})
	for _, name := range []string{"chat", "a"} {
		if served, code, err := s.chat(name); err != nil || code != http.StatusOK || served != "a" {
			t.Fatalf("streamed chat %s: served by %q, code %d, err %v", name, served, code, err)
		}
		var got struct {
			Model string `json:"model"`
		}
		if code := s.postJSON("/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[]}`, name), &got); code != http.StatusOK || got.Model != "a" {
			t.Fatalf("chat %s: %d %+v", name, code, got)
		}
	}
}

// TestDocumentOCR: a document reaches the fake Docling through the real
// adapter and comes back as pages; a URL never loads the model; Docling's
// reasonless 500 becomes a 422.
func TestDocumentOCR(t *testing.T) {
	failing := fakeModel("broken", catalog.ModalityDocument, "fake-docling")
	failing.Args = append(slices.Clone(defaultArgs), "FAKE_DOCLING_FAIL=pages")
	s := newStackWith(t, 4096, []catalog.Model{fakeModel("doc", catalog.ModalityDocument, "fake-docling"), failing})
	pdf := "data:application/pdf;base64," + base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 fake"))

	var url apiError
	code := s.postJSON("/v1/ocr", `{"model":"doc","document":{"type":"document_url","document_url":"http://169.254.169.254/"}}`, &url)
	if code != http.StatusBadRequest || url.Error.Code != "invalid_request" {
		t.Fatalf("URL document: %d %+v", code, url.Error)
	}
	if n := s.be.startCount(); n != 0 {
		t.Fatalf("started %d runtimes for a refused request", n)
	}

	var got struct {
		Model string `json:"model"`
		Pages []struct {
			Index    int    `json:"index"`
			Markdown string `json:"markdown"`
			Tables   []struct {
				Rows [][]string `json:"rows"`
			} `json:"tables"`
		} `json:"pages"`
		UsageInfo struct {
			PagesProcessed int `json:"pages_processed"`
		} `json:"usage_info"`
	}
	code = s.postJSON("/v1/ocr", `{"model":"doc","document":{"type":"document_url","document_url":"`+pdf+`"}}`, &got)
	if code != http.StatusOK || got.Model != "doc" || len(got.Pages) != 2 || got.UsageInfo.PagesProcessed != 2 {
		t.Fatalf("OCR: %d %+v", code, got)
	}
	if got.Pages[0].Markdown != "fake page 1" || len(got.Pages[1].Tables) != 1 || got.Pages[1].Tables[0].Rows[1][1] != "42" {
		t.Fatalf("pages %+v", got.Pages)
	}

	var bad apiError
	code = s.postJSON("/v1/ocr", `{"model":"broken","document":{"type":"document_url","document_url":"`+pdf+`"}}`, &bad)
	if code != http.StatusUnprocessableEntity || bad.Error.Code != "document_unprocessable" {
		t.Fatalf("Docling 500: %d %+v", code, bad.Error)
	}
}
