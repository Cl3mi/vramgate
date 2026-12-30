package docling

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"strings"
	"testing"

	"github.com/Cl3mi/vramgate/internal/adapter"
)

var update = flag.Bool("update", false, "rewrite testdata/response.golden.json")

type ocrResponse struct {
	Model string `json:"model"`
	Pages []struct {
		Index      int    `json:"index"`
		Markdown   string `json:"markdown"`
		Images     []any  `json:"images"`
		Dimensions struct {
			DPI    int `json:"dpi"`
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"dimensions"`
		Tables []struct {
			ID       string     `json:"id"`
			Markdown string     `json:"markdown"`
			Rows     [][]string `json:"rows"`
		} `json:"tables"`
		Blocks []struct {
			Type string             `json:"type"`
			Text string             `json:"text"`
			BBox map[string]float64 `json:"bbox"`
		} `json:"blocks"`
	} `json:"pages"`
	UsageInfo struct {
		PagesProcessed int `json:"pages_processed"`
		DocSizeBytes   int `json:"doc_size_bytes"`
	} `json:"usage_info"`
}

func TestResponseGolden(t *testing.T) {
	in, err := os.ReadFile("testdata/convert.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	out, err := response("doc", 460191)(in)
	if err != nil {
		t.Fatal(err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, out, "", " "); err != nil {
		t.Fatal(err)
	}
	pretty.WriteByte('\n')
	if *update {
		if err := os.WriteFile("testdata/response.golden.json", pretty.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/response.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pretty.Bytes(), want) {
		t.Errorf("response differs from testdata/response.golden.json (go test -run TestResponseGolden -update):\n%s", pretty.String())
	}

	// What the golden file must say, whatever it holds.
	var r ocrResponse
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	if r.Model != "doc" || len(r.Pages) != 2 || r.UsageInfo.PagesProcessed != 2 || r.UsageInfo.DocSizeBytes != 460191 {
		t.Fatalf("response %+v", r)
	}
	p1, p2 := r.Pages[0], r.Pages[1]
	if p1.Index != 0 || p2.Index != 1 {
		t.Errorf("indexes %d %d", p1.Index, p2.Index)
	}
	for _, p := range r.Pages {
		if p.Dimensions.DPI != 72 || p.Dimensions.Width != 595 || p.Dimensions.Height != 842 || p.Images == nil {
			t.Errorf("page %d: dimensions %+v, images %v", p.Index, p.Dimensions, p.Images)
		}
		if strings.Contains(p.Markdown, "vramgate:page-break") {
			t.Errorf("page %d markdown has the page break", p.Index)
		}
	}
	if !strings.Contains(p1.Markdown, "VRAMGATE-DOC-7319") || !strings.Contains(p1.Markdown, "5280") || strings.Contains(p1.Markdown, "4711") {
		t.Errorf("page 1 markdown %q", p1.Markdown)
	}
	if len(p1.Blocks) == 0 || p1.Blocks[0].Type != "text" || !strings.Contains(p1.Blocks[0].Text, "Prüfbericht") {
		t.Errorf("page 1 blocks %+v", p1.Blocks)
	}
	// Top-left origin: the first line is near the top of the page.
	if b := p1.Blocks[0].BBox; b["t"] > 100 || b["b"] <= b["t"] || b["r"] <= b["l"] {
		t.Errorf("page 1 block box %v", b)
	}
	if len(p2.Tables) != 1 || len(p1.Tables) != 0 {
		t.Fatalf("tables %d %d", len(p1.Tables), len(p2.Tables))
	}
	tbl := p2.Tables[0]
	flat := strings.Join(append(append(tbl.Rows[0], tbl.Rows[1]...), tbl.Rows[2]...), " ")
	for _, want := range []string{"Größe", "4711", "8152", "Lagerbuchse"} {
		if !strings.Contains(flat, want) || !strings.Contains(tbl.Markdown, want) {
			t.Errorf("table lacks %q: %v / %q", want, tbl.Rows, tbl.Markdown)
		}
	}
	if tbl.ID != "tbl-0" || len(p2.Blocks) != 1 || p2.Blocks[0].Type != "table" {
		t.Errorf("table id %q, page 2 blocks %+v", tbl.ID, p2.Blocks)
	}
}

// convertResult is a Docling response with the given status and errors and
// a document of n empty pages.
func convertResult(status string, errs string, n int) []byte {
	pages := []string{}
	md := []string{}
	for i := 1; i <= n; i++ {
		pages = append(pages, `"`+string(rune('0'+i))+`": {"size": {"width": 612, "height": 792}, "page_no": `+string(rune('0'+i))+`}`)
		md = append(md, "")
	}
	return []byte(`{"document": {"md_content": ` + quote(strings.Join(md, "\n\n"+pageBreak+"\n\n")) + `, "json_content": {
		"body": {"children": []}, "furniture": {"children": []}, "texts": [], "tables": [], "pictures": [], "groups": [],
		"pages": {` + strings.Join(pages, ",") + `}}}, "status": "` + status + `", "errors": ` + errs + `}`)
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestResponseBlankPage(t *testing.T) {
	out, err := response("doc", 10)(convertResult("success", "[]", 1))
	if err != nil {
		t.Fatal(err)
	}
	var r ocrResponse
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Pages) != 1 || r.Pages[0].Markdown != "" || r.UsageInfo.PagesProcessed != 1 || r.Pages[0].Dimensions.Width != 612 {
		t.Fatalf("%s", out)
	}
	if r.Pages[0].Tables == nil || r.Pages[0].Blocks == nil {
		t.Errorf("tables and blocks must be lists: %s", out)
	}
}

func TestResponseFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		in     []byte
		status int
		code   string
		msg    string
	}{
		{"partial", convertResult("partial_success", `[{"error_message": "Page 2 failed to parse.", "category": "backend_failure", "page_no": 2}]`, 2),
			422, "document_unprocessable", "Page 2 failed to parse."},
		{"timeout", convertResult("partial_success", `[{"error_message": "document timeout exceeded", "category": "timeout", "page_no": 1}]`, 2),
			504, "timeout", "not converted in time"},
		{"failure", convertResult("failure", `[]`, 0), 422, "document_unprocessable", "could not be converted"},
		{"skipped", convertResult("skipped", `[]`, 0), 422, "document_unprocessable", "could not be converted"},
		{"no json", []byte(`{"document": {"md_content": "x", "json_content": null}, "status": "success", "errors": []}`), 502, "upstream_error", "no document"},
		{"not json", []byte(`<html>`), 502, "upstream_error", "invalid"},
		{"more markdown pages than pages", []byte(`{"document": {"md_content": "a\n` + pageBreak + `\nb", "json_content": {"pages": {"1": {"size": {"width": 1, "height": 1}, "page_no": 1}}, "body": {"children": []}, "furniture": {"children": []}}}, "status": "success", "errors": []}`),
			502, "upstream_error", "pages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := response("doc", 10)(tc.in)
			var se *adapter.StatusError
			if !errors.As(err, &se) || se.Status != tc.status || se.Code != tc.code || !strings.Contains(se.Message, tc.msg) {
				t.Fatalf("err %#v, want %d %s containing %q", err, tc.status, tc.code, tc.msg)
			}
		})
	}
}

// TestRuntimeErrors: Docling answers HTTP 500 without a reason for a
// document it cannot read, one with too many pages, a page range outside
// it, and its own failures (testdata/README.md).
func TestRuntimeErrors(t *testing.T) {
	up, err := rewrite(t, Adapter{MaxPages: 7}, ocrBody(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	se, ok := up.Errors[500]
	if !ok || se.Status != 422 || se.Code != "document_unprocessable" || !strings.Contains(se.Message, "more than 7 pages") {
		t.Fatalf("errors %+v", up.Errors)
	}
	up, _ = rewrite(t, Adapter{MaxPages: 7}, ocrBody(t, map[string]any{"pages": []int{4}}))
	if !strings.Contains(up.Errors[500].Message, "requested pages") {
		t.Errorf("with pages: %+v", up.Errors[500])
	}
}
