package docling

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Cl3mi/vramgate/internal/adapter"
)

var pdf = []byte("%PDF-1.4 test")

func dataURI(typ string, b []byte) string {
	return "data:" + typ + ";base64," + base64.StdEncoding.EncodeToString(b)
}

func ocrBody(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	body := map[string]any{"model": "document", "document": map[string]any{"type": "document_url", "document_url": dataURI("application/pdf", pdf)}}
	for k, v := range fields {
		if v == nil {
			delete(body, k)
			continue
		}
		body[k] = v
	}
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// parts returns the multipart form of an upstream request: values by name,
// and the file part's name, type and bytes.
func parts(t *testing.T, up adapter.Upstream) (map[string][]string, string, string, []byte) {
	t.Helper()
	mt, params, err := mime.ParseMediaType(up.ContentType)
	if err != nil || mt != "multipart/form-data" {
		t.Fatalf("content type %q", up.ContentType)
	}
	mr := multipart.NewReader(bytes.NewReader(up.Body), params["boundary"])
	values := map[string][]string{}
	var name, typ string
	var file []byte
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(p)
		if p.FormName() == "files" {
			name, typ, file = p.FileName(), p.Header.Get("Content-Type"), data
			continue
		}
		values[p.FormName()] = append(values[p.FormName()], string(data))
	}
	return values, name, typ, file
}

func rewrite(t *testing.T, a Adapter, body []byte) (adapter.Upstream, error) {
	t.Helper()
	r := httptest.NewRequest("POST", Route, bytes.NewReader(body))
	return a.Rewrite(Route, model(), r, body)
}

func TestRewritePDF(t *testing.T) {
	up, err := rewrite(t, Adapter{}, ocrBody(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if up.Path != "/v1/convert/file" || up.Response == nil {
		t.Fatalf("upstream %+v", up)
	}
	values, name, typ, file := parts(t, up)
	if name != "document.pdf" || typ != "application/pdf" || !bytes.Equal(file, pdf) {
		t.Errorf("file %q %q %q", name, typ, file)
	}
	want := map[string][]string{
		"to_formats": {"md", "json"}, "do_ocr": {"true"}, "force_ocr": {"false"}, "ocr_engine": {"easyocr"},
		"ocr_lang": {"de", "en"}, "table_mode": {"accurate"}, "do_table_structure": {"true"},
		"image_export_mode": {"placeholder"}, "abort_on_error": {"true"},
		"md_page_break_placeholder": {pageBreak}, "document_timeout": {"900"},
	}
	for k, v := range want {
		if strings.Join(values[k], ",") != strings.Join(v, ",") {
			t.Errorf("%s = %v, want %v", k, values[k], v)
		}
	}
	if len(values) != len(want) {
		t.Errorf("options %v, want only %v", values, want)
	}
}

func TestRewriteImage(t *testing.T) {
	png := []byte("\x89PNG\r\n")
	for _, doc := range []any{
		map[string]any{"type": "image_url", "image_url": dataURI("image/png", png)},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURI("image/png", png)}},
		map[string]any{"type": "document_url", "document_url": map[string]any{"url": dataURI("image/png", png)}},
	} {
		up, err := rewrite(t, Adapter{}, ocrBody(t, map[string]any{"document": doc}))
		if err != nil {
			t.Fatalf("%v: %v", doc, err)
		}
		if _, name, typ, file := parts(t, up); name != "document.png" || typ != "image/png" || !bytes.Equal(file, png) {
			t.Errorf("%v: file %q %q", doc, name, typ)
		}
	}
}

// TestRewriteDataURIParameters: RFC 2397 allows parameters before
// ";base64", and the media type is case-insensitive.
func TestRewriteDataURIParameters(t *testing.T) {
	uri := "data:Application/PDF;name=report.pdf;base64," + base64.StdEncoding.EncodeToString(pdf)
	up, err := rewrite(t, Adapter{}, ocrBody(t, map[string]any{"document": map[string]any{"type": "document_url", "document_url": uri}}))
	if err != nil {
		t.Fatal(err)
	}
	if _, name, typ, file := parts(t, up); name != "document.pdf" || typ != "application/pdf" || !bytes.Equal(file, pdf) {
		t.Errorf("file %q %q %q", name, typ, file)
	}
}

func TestRewritePages(t *testing.T) {
	up, err := rewrite(t, Adapter{}, ocrBody(t, map[string]any{"pages": []int{1, 2, 3}}))
	if err != nil {
		t.Fatal(err)
	}
	if values, _, _, _ := parts(t, up); strings.Join(values["page_range"], ",") != "2,4" {
		t.Errorf("page_range %v, want [2 4]", values["page_range"])
	}
}

func TestRewriteRefuses(t *testing.T) {
	big := dataURI("application/pdf", make([]byte, 101))
	for _, tc := range []struct {
		name   string
		fields map[string]any
		want   string
	}{
		{"http url", map[string]any{"document": map[string]any{"type": "document_url", "document_url": "http://169.254.169.254/latest"}}, "inline data: URI"},
		{"https url", map[string]any{"document": map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}}}, "inline data: URI"},
		{"file url", map[string]any{"document": map[string]any{"type": "document_url", "document_url": "file:///etc/passwd"}}, "inline data: URI"},
		{"html", map[string]any{"document": map[string]any{"type": "document_url", "document_url": dataURI("text/html", []byte("<p>"))}}, "not a PDF or an image"},
		{"not base64", map[string]any{"document": map[string]any{"type": "document_url", "document_url": "data:application/pdf,%25PDF"}}, "base64"},
		{"bad base64", map[string]any{"document": map[string]any{"type": "document_url", "document_url": "data:application/pdf;base64,!!!"}}, "base64"},
		{"empty", map[string]any{"document": map[string]any{"type": "document_url", "document_url": "data:application/pdf;base64,"}}, "empty"},
		{"no document", map[string]any{"document": nil}, "document"},
		{"unknown type", map[string]any{"document": map[string]any{"type": "file", "file_id": "x"}}, "document_url or image_url"},
		{"not contiguous", map[string]any{"pages": []int{0, 2}}, "contiguous"},
		{"negative", map[string]any{"pages": []int{-1}}, "pages"},
		{"no pages", map[string]any{"pages": []int{}}, "pages"},
		{"images", map[string]any{"include_image_base64": true}, "include_image_base64"},
		{"bbox annotation", map[string]any{"bbox_annotation_format": map[string]any{"type": "json_schema"}}, "annotations"},
		{"document annotation", map[string]any{"document_annotation_format": map[string]any{"type": "text"}}, "annotations"},
		{"annotation prompt", map[string]any{"document_annotation_prompt": "x"}, "annotations"},
		{"too large", map[string]any{"document": map[string]any{"type": "document_url", "document_url": big}}, "exceeds 100 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := rewrite(t, Adapter{MaxBytes: 100}, ocrBody(t, tc.fields))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want it to contain %q", err, tc.want)
			}
		})
	}
	if _, err := rewrite(t, Adapter{MaxBytes: 100}, ocrBody(t, map[string]any{"document": map[string]any{"type": "document_url", "document_url": big}})); !errors.Is(err, adapter.ErrTooLarge) {
		t.Errorf("too large: %v, want adapter.ErrTooLarge", err)
	}
}

// TestRewriteIgnores: fields that LiteLLM or a Mistral client may send and
// that change nothing are accepted.
func TestRewriteIgnores(t *testing.T) {
	_, err := rewrite(t, Adapter{}, ocrBody(t, map[string]any{
		"id": "x", "table_format": "markdown", "extract_header": true, "include_image_base64": false,
		"bbox_annotation_format": json.RawMessage("null"), "image_limit": 3,
	}))
	if err != nil {
		t.Fatal(err)
	}
}

func TestRewriteOtherRoutes(t *testing.T) {
	up, err := Adapter{}.Rewrite("/v1/chat/completions", model(), httptest.NewRequest("POST", "/", nil), []byte("{}"))
	if err != nil || up.Body != nil || up.Path != "" {
		t.Fatalf("%+v, %v", up, err)
	}
}
