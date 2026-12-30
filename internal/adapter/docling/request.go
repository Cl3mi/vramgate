package docling

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

// Route is the gateway's document OCR endpoint, in Mistral's OCR format.
const Route = "/v1/ocr"

// pageBreak separates the pages in Docling's Markdown; response splits on
// it. A document whose own text holds it splits into more parts than it
// has pages, which response refuses rather than shift the pages.
const pageBreak = "<!-- vramgate:page-break -->"

// types are the documents accepted, with the file name extension Docling
// is given (it also sniffs the content).
var types = map[string]string{
	"application/pdf": ".pdf",
	"image/png":       ".png",
	"image/jpeg":      ".jpg",
	"image/tiff":      ".tiff",
	"image/bmp":       ".bmp",
	"image/webp":      ".webp",
}

// unsupported are request fields of Mistral's OCR API that vramgate does
// not offer; a request that sets one is refused rather than answered
// without it.
var unsupported = []string{"bbox_annotation_format", "document_annotation_format", "document_annotation_prompt"}

// Rewrite turns a Mistral OCR request into a docling-serve conversion of
// the inline document, with options vramgate fixes: embedded text where a
// PDF has it, EasyOCR in German and English where it does not, accurate
// table structure, Markdown and Docling's JSON out. Only an inline data:
// URI is accepted: a URL would make the runtime fetch it. Other routes are
// not rewritten.
func (a Adapter) Rewrite(route string, m catalog.Model, _ *http.Request, body []byte) (adapter.Upstream, error) {
	if route != Route {
		return adapter.Upstream{}, nil
	}
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil {
		return adapter.Upstream{}, errors.New("request body must be a JSON object")
	}
	for _, k := range unsupported {
		if v, ok := req[k]; ok && string(v) != "null" {
			return adapter.Upstream{}, fmt.Errorf("%s: annotations are not supported", k)
		}
	}
	if v, ok := req["include_image_base64"]; ok {
		var include bool
		if json.Unmarshal(v, &include) != nil || include {
			return adapter.Upstream{}, errors.New("include_image_base64: returning page images is not supported")
		}
	}
	typ, data, err := a.document(req["document"])
	if err != nil {
		return adapter.Upstream{}, err
	}
	first, last, err := pageRange(req["pages"])
	if err != nil {
		return adapter.Upstream{}, err
	}

	var out bytes.Buffer
	mw := multipart.NewWriter(&out)
	fields := requestOptions(int(m.RequestTimeout.Seconds()))
	if first > 0 {
		fields = append(fields, [2]string{"page_range", strconv.Itoa(first)}, [2]string{"page_range", strconv.Itoa(last)})
	}
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return adapter.Upstream{}, err
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="files"; filename="document`+types[typ]+`"`)
	h.Set("Content-Type", typ)
	w, err := mw.CreatePart(h)
	if err != nil {
		return adapter.Upstream{}, err
	}
	if _, err := w.Write(data); err != nil {
		return adapter.Upstream{}, err
	}
	if err := mw.Close(); err != nil {
		return adapter.Upstream{}, err
	}

	unreadable := fmt.Sprintf("the document could not be converted: it is damaged, not a PDF or image, or has more than %d pages", a.maxPages())
	if first > 0 {
		unreadable += ", or the requested pages are not in it"
	}
	return adapter.Upstream{
		Path:        "/v1/convert/file",
		Body:        out.Bytes(),
		ContentType: mw.FormDataContentType(),
		Response:    response(m.ID, len(data)),
		// Docling answers 500 without a reason for all of these.
		Errors: map[int]adapter.StatusError{
			http.StatusInternalServerError: {Status: http.StatusUnprocessableEntity, Code: "document_unprocessable", Message: unreadable},
		},
	}, nil
}

// requestOptions are the conversion options of every request.
func requestOptions(timeoutSeconds int) [][2]string {
	return [][2]string{
		{"to_formats", "md"}, {"to_formats", "json"},
		{"do_ocr", "true"}, {"force_ocr", "false"},
		{"ocr_engine", "easyocr"}, {"ocr_lang", "de"}, {"ocr_lang", "en"},
		{"table_mode", "accurate"}, {"do_table_structure", "true"},
		{"image_export_mode", "placeholder"},
		{"abort_on_error", "true"},
		{"md_page_break_placeholder", pageBreak},
		{"document_timeout", strconv.Itoa(timeoutSeconds)},
	}
}

// document returns the media type and the bytes of the request's inline
// document. It takes Mistral's {"type": "document_url", "document_url":
// "data:…"} and {"type": "image_url", "image_url": "data:…"}, the URL also
// as {"url": "data:…"}, and either kind of document under either key.
func (a Adapter) document(raw json.RawMessage) (string, []byte, error) {
	var doc map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &doc) != nil || doc == nil {
		return "", nil, errors.New(`document is required: {"type": "document_url", "document_url": "data:application/pdf;base64,…"}`)
	}
	var kind string
	_ = json.Unmarshal(doc["type"], &kind)
	if kind != "document_url" && kind != "image_url" {
		return "", nil, errors.New("document.type must be document_url or image_url")
	}
	var uri string
	if json.Unmarshal(doc[kind], &uri) != nil {
		var obj struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(doc[kind], &obj) != nil {
			return "", nil, fmt.Errorf("document.%s must be a string or {\"url\": …}", kind)
		}
		uri = obj.URL
	}
	meta, payload, ok := strings.Cut(uri, ",")
	if !ok || !strings.HasPrefix(meta, "data:") {
		return "", nil, errors.New("the document must be an inline data: URI (data:application/pdf;base64,…); URLs are not fetched")
	}
	// data:<type>[;<parameter>=<value>…];base64 (RFC 2397)
	params := strings.Split(strings.TrimPrefix(meta, "data:"), ";")
	typ := strings.ToLower(strings.TrimSpace(params[0]))
	if _, ok := types[typ]; !ok {
		return "", nil, fmt.Errorf("document type %q is not a PDF or an image (png, jpeg, tiff, bmp, webp)", typ)
	}
	if len(params) < 2 || params[len(params)-1] != "base64" {
		return "", nil, errors.New("the document's data: URI must be base64 encoded")
	}
	if n := int64(base64.StdEncoding.DecodedLen(len(payload))); n > a.maxBytes()+2 {
		return "", nil, fmt.Errorf("%w: the document exceeds %d bytes", adapter.ErrTooLarge, a.maxBytes())
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", nil, errors.New("the document's data: URI is not valid base64")
	}
	if int64(len(data)) > a.maxBytes() {
		return "", nil, fmt.Errorf("%w: the document exceeds %d bytes", adapter.ErrTooLarge, a.maxBytes())
	}
	if len(data) == 0 {
		return "", nil, errors.New("the document is empty")
	}
	return typ, data, nil
}

// pageRange converts Mistral's pages, 0-based indexes, to Docling's
// 1-based, inclusive page range; 0, 0 when the request names none. Docling
// takes a range, so the pages must be contiguous.
func pageRange(raw json.RawMessage) (int, int, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, 0, nil
	}
	var pages []int
	if err := json.Unmarshal(raw, &pages); err != nil || len(pages) == 0 {
		return 0, 0, errors.New("pages must be a non-empty list of page indexes")
	}
	for i, p := range pages {
		if p < 0 {
			return 0, 0, errors.New("pages must not be negative")
		}
		if i > 0 && p != pages[i-1]+1 {
			return 0, 0, errors.New("pages must be contiguous and ascending, e.g. [2, 3, 4]")
		}
	}
	return pages[0] + 1, pages[len(pages)-1] + 1, nil
}
