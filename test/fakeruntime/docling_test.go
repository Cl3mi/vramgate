package fakeruntime

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func convert(t *testing.T, c Config, withFile bool) (*http.Response, map[string]any) {
	t.Helper()
	srv := httptest.NewServer(New(c))
	defer srv.Close()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("md_page_break_placeholder", "<!-- br -->")
	if withFile {
		w, _ := mw.CreateFormFile("files", "document.pdf")
		_, _ = w.Write([]byte("%PDF-1.4"))
	}
	_ = mw.Close()
	resp, err := http.Post(srv.URL+"/v1/convert/file", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func TestDoclingConvert(t *testing.T) {
	resp, out := convert(t, Config{}, true)
	if resp.StatusCode != 200 || out["status"] != "success" {
		t.Fatalf("%d %v", resp.StatusCode, out)
	}
	doc := out["document"].(map[string]any)
	md := doc["md_content"].(string)
	if parts := strings.Split(md, "<!-- br -->"); len(parts) != 2 || !strings.Contains(parts[0], "fake page 1") || !strings.Contains(parts[1], "| fake | 42 |") {
		t.Errorf("markdown %q", md)
	}
	j := doc["json_content"].(map[string]any)
	if len(j["pages"].(map[string]any)) != 2 || len(j["tables"].([]any)) != 1 {
		t.Errorf("json %v", j)
	}
}

func TestDoclingConvertFailures(t *testing.T) {
	if resp, _ := convert(t, Config{}, false); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("no file: %d", resp.StatusCode)
	}
	resp, out := convert(t, Config{DoclingFail: "pages"}, true)
	if resp.StatusCode != 500 || out["detail"] != "Internal processing error." {
		t.Errorf("pages: %d %v", resp.StatusCode, out)
	}
	resp, out = convert(t, Config{DoclingFail: "partial"}, true)
	if resp.StatusCode != 200 || out["status"] != "partial_success" {
		t.Errorf("partial: %d %v", resp.StatusCode, out)
	}
	if c, err := ParseEnv([]string{"FAKE_DOCLING_FAIL=pages"}); err != nil || c.DoclingFail != "pages" {
		t.Errorf("ParseEnv: %+v %v", c, err)
	}
}
