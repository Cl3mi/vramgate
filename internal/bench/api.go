package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// API sends the fixed workloads to an OpenAI-compatible base URL.
type API struct {
	Base string
	Key  string
	HTTP *http.Client
}

// Timing is one streamed chat completion. TTFB is the time to the first
// content token, Decode the time from the first to the last one.
type Timing struct {
	TTFB, Total time.Duration
	Tokens      int
	Decode      time.Duration
}

// StatusError is a non-2xx answer. Body is cut to 300 bytes; the request
// and the key are never part of it.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, http.StatusText(e.Status), e.Body)
}

// The fixed workloads.
const (
	chatPrompt = "Write a short story about a lighthouse keeper who finds a message in a bottle."
	ocrPrompt  = "Describe the shapes and colors in this image."
	maxTokens  = 128
	// AudioSeconds is the length of the asr workload's audio.
	AudioSeconds = 10
	batch        = 16
)

func (a API) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return http.DefaultClient
}

// post sends body to path and returns the response once its headers
// arrived. A non-2xx answer is a *StatusError.
func (a API) post(ctx context.Context, path, contentType string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.Base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	if a.Key != "" {
		req.Header.Set("Authorization", "Bearer "+a.Key)
	}
	resp, err := a.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		body := string(data)
		if a.Key != "" {
			body = strings.ReplaceAll(body, a.Key, "[key]") // a server that echoes it
		}
		return nil, &StatusError{Status: resp.StatusCode, Body: truncate(strings.TrimSpace(body), 300)}
	}
	return resp, nil
}

// postJSON sends v and decodes the answer into out.
func (a API) postJSON(ctx context.Context, path string, v, out any) (time.Duration, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return 0, err
	}
	start := time.Now()
	resp, err := a.post(ctx, path, "application/json", body)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out == nil {
		out = &json.RawMessage{}
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return time.Since(start), nil
}

// Chat streams the chat workload from model, with image (a PNG) for an
// ocr model. Tokens come from the usage chunk, or else from the number of
// content deltas. A stream that ends without [DONE] is an error.
func (a API) Chat(ctx context.Context, model string, image []byte) (Timing, error) {
	var content any = chatPrompt
	if image != nil {
		content = []any{
			map[string]any{"type": "text", "text": ocrPrompt},
			map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)}},
		}
	}
	body, err := json.Marshal(map[string]any{
		"model":          model,
		"messages":       []any{map[string]any{"role": "user", "content": content}},
		"max_tokens":     maxTokens,
		"temperature":    0,
		"stream":         true,
		"stream_options": map[string]bool{"include_usage": true},
	})
	if err != nil {
		return Timing{}, err
	}
	start := time.Now()
	resp, err := a.post(ctx, "/v1/chat/completions", "application/json", body)
	if err != nil {
		return Timing{}, err
	}
	defer resp.Body.Close()
	var (
		t           Timing
		first, last time.Time
		deltas      int
		done        bool
	)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			done = true
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return Timing{}, fmt.Errorf("stream: %w", err)
		}
		if len(chunk.Error) > 0 {
			return Timing{}, fmt.Errorf("stream: error %s", truncate(string(chunk.Error), 300))
		}
		for _, c := range chunk.Choices {
			if c.Delta.Content == "" {
				continue
			}
			now := time.Now()
			if first.IsZero() {
				first = now
			}
			last = now
			deltas++
		}
		if chunk.Usage != nil && chunk.Usage.CompletionTokens > 0 {
			t.Tokens = chunk.Usage.CompletionTokens
		}
	}
	if err := sc.Err(); err != nil {
		return Timing{}, fmt.Errorf("stream: %w", err)
	}
	if !done {
		return Timing{}, errors.New("stream: ended without [DONE]")
	}
	if first.IsZero() {
		return Timing{}, errors.New("stream: no content")
	}
	if t.Tokens == 0 {
		t.Tokens = deltas
	}
	t.TTFB, t.Decode, t.Total = first.Sub(start), last.Sub(first), time.Since(start)
	return t, nil
}

// DecodeRate is the decode speed in tokens per second, or false when the
// stream had fewer than two tokens.
func (t Timing) DecodeRate() (float64, bool) {
	if t.Tokens < 2 || t.Decode <= 0 {
		return 0, false
	}
	return float64(t.Tokens-1) / t.Decode.Seconds(), true
}

// texts returns n short texts for the embed and rerank workloads.
func texts(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "Document " + strconv.Itoa(i+1) + ": the lighthouse on the northern cape was rebuilt in stone after the storm."
	}
	return out
}

// Embed sends 16 texts to model.
func (a API) Embed(ctx context.Context, model string) (time.Duration, error) {
	return a.postJSON(ctx, "/v1/embeddings", map[string]any{"model": model, "input": texts(batch)}, nil)
}

// Rerank sends one query and 16 documents to model.
func (a API) Rerank(ctx context.Context, model string) (time.Duration, error) {
	return a.postJSON(ctx, "/v1/rerank", map[string]any{"model": model, "query": "When was the lighthouse rebuilt?", "documents": texts(batch)}, nil)
}

// Transcribe sends the 10 s WAV to model.
func (a API) Transcribe(ctx context.Context, model string) (time.Duration, error) {
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	_ = mw.WriteField("model", model)
	_ = mw.WriteField("response_format", "json")
	fw, err := mw.CreateFormFile("file", "bench.wav")
	if err != nil {
		return 0, err
	}
	_, _ = fw.Write(WAV(AudioSeconds))
	if err := mw.Close(); err != nil {
		return 0, err
	}
	start := time.Now()
	resp, err := a.post(ctx, "/v1/audio/transcriptions", mw.FormDataContentType(), b.Bytes())
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

// Document sends the two-page PDF to model and returns the pages the
// gateway reports it processed.
func (a API) Document(ctx context.Context, model string) (time.Duration, int, error) {
	var out struct {
		UsageInfo struct {
			PagesProcessed int `json:"pages_processed"`
		} `json:"usage_info"`
	}
	d, err := a.postJSON(ctx, "/v1/ocr", map[string]any{"model": model, "document": map[string]string{
		"type": "document_url", "document_url": "data:application/pdf;base64," + base64.StdEncoding.EncodeToString(PDF()),
	}}, &out)
	return d, out.UsageInfo.PagesProcessed, err
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
