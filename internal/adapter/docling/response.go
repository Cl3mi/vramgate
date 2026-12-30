package docling

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Cl3mi/vramgate/internal/adapter"
)

// The response, Mistral's OCR format with two additions per page: its
// tables as structured cells and its layout blocks.
type (
	ocrResult struct {
		Model     string    `json:"model"`
		Pages     []ocrPage `json:"pages"`
		UsageInfo usageInfo `json:"usage_info"`
	}
	ocrPage struct {
		Index      int        `json:"index"`
		Markdown   string     `json:"markdown"`
		Images     []struct{} `json:"images"`
		Dimensions dimensions `json:"dimensions"`
		Tables     []table    `json:"tables"`
		Blocks     []block    `json:"blocks"`
	}
	dimensions struct {
		DPI    int `json:"dpi"`
		Width  int `json:"width"`
		Height int `json:"height"`
	}
	table struct {
		ID       string     `json:"id"`
		Markdown string     `json:"markdown"`
		Rows     [][]string `json:"rows"`
	}
	// block is one item of the page's layout in reading order: its Docling
	// label (text, section_header, list_item, table, picture, caption,
	// footnote, page_header, page_footer, formula, code, …), its text and
	// its box in points from the top-left corner.
	block struct {
		Type string `json:"type"`
		Text string `json:"text"`
		BBox box    `json:"bbox"`
	}
	box struct {
		L float64 `json:"l"`
		T float64 `json:"t"`
		R float64 `json:"r"`
		B float64 `json:"b"`
	}
	usageInfo struct {
		PagesProcessed int `json:"pages_processed"`
		DocSizeBytes   int `json:"doc_size_bytes"`
	}
)

// Docling's response to /v1/convert/file, the parts that are read.
type (
	convertResponse struct {
		Document struct {
			MDContent   string      `json:"md_content"`
			JSONContent *doclingDoc `json:"json_content"`
		} `json:"document"`
		Status string `json:"status"`
		Errors []struct {
			Message  string `json:"error_message"`
			Category string `json:"category"`
		} `json:"errors"`
	}
	doclingDoc struct {
		Body      node            `json:"body"`
		Furniture node            `json:"furniture"`
		Groups    []node          `json:"groups"`
		Texts     []node          `json:"texts"`
		Tables    []node          `json:"tables"`
		Pictures  []node          `json:"pictures"`
		Pages     map[string]page `json:"pages"`
	}
	page struct {
		PageNo int `json:"page_no"`
		Size   struct {
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
		} `json:"size"`
	}
	node struct {
		Label    string `json:"label"`
		Text     string `json:"text"`
		Children []struct {
			Ref string `json:"$ref"`
		} `json:"children"`
		Prov []struct {
			PageNo int `json:"page_no"`
			BBox   struct {
				L, T, R, B  float64
				CoordOrigin string `json:"coord_origin"`
			} `json:"bbox"`
		} `json:"prov"`
		Data *struct {
			Grid [][]struct {
				Text string `json:"text"`
			} `json:"grid"`
		} `json:"data"`
	}
)

// maxErrorText bounds Docling's error messages passed to the client.
const maxErrorText = 1024

// response returns the rewrite of a Docling conversion of a document of
// size bytes into the OCR response of model. A conversion that is not a
// complete success is an error: a timeout 504, any other 422 with
// Docling's messages (they name pages and stages, not content).
func response(model string, size int) func([]byte) ([]byte, error) {
	return func(body []byte) ([]byte, error) {
		var cr convertResponse
		if err := json.Unmarshal(body, &cr); err != nil {
			return nil, &adapter.StatusError{Status: http.StatusBadGateway, Code: "upstream_error", Message: "the document runtime gave an invalid answer"}
		}
		if cr.Status != "success" || len(cr.Errors) > 0 {
			return nil, conversionError(cr)
		}
		doc := cr.Document.JSONContent
		if doc == nil {
			return nil, &adapter.StatusError{Status: http.StatusBadGateway, Code: "upstream_error", Message: "the document runtime returned no document"}
		}
		pages := make([]page, 0, len(doc.Pages))
		for _, p := range doc.Pages {
			pages = append(pages, p)
		}
		slices.SortFunc(pages, func(a, b page) int { return a.PageNo - b.PageNo })
		md := strings.Split(cr.Document.MDContent, pageBreak)
		if len(pages) == 0 {
			md = nil
		}
		if len(md) > len(pages) {
			return nil, &adapter.StatusError{Status: http.StatusBadGateway, Code: "upstream_error",
				Message: fmt.Sprintf("the document runtime returned %d parts of Markdown for %d pages", len(md), len(pages))}
		}
		out := ocrResult{Model: model, Pages: make([]ocrPage, len(pages)), UsageInfo: usageInfo{PagesProcessed: len(pages), DocSizeBytes: size}}
		at := map[int]int{} // page number → index in out.Pages
		for i, p := range pages {
			out.Pages[i] = ocrPage{
				Index:      p.PageNo - 1,
				Images:     []struct{}{},
				Dimensions: dimensions{DPI: 72, Width: int(math.Round(p.Size.Width)), Height: int(math.Round(p.Size.Height))},
				Tables:     []table{},
				Blocks:     []block{},
			}
			if i < len(md) {
				out.Pages[i].Markdown = strings.TrimSpace(md[i])
			}
			at[p.PageNo] = i
		}
		w := walker{doc: doc, out: &out, at: at, seen: map[string]bool{}}
		w.walk(doc.Body)
		w.walk(doc.Furniture)
		return json.Marshal(out)
	}
}

// conversionError is the error for a conversion that did not fully succeed.
func conversionError(cr convertResponse) error {
	var msgs []string
	for _, e := range cr.Errors {
		if e.Category == "timeout" {
			return &adapter.StatusError{Status: http.StatusGatewayTimeout, Code: "timeout", Message: "the document was not converted in time"}
		}
		if e.Message != "" && !slices.Contains(msgs, e.Message) {
			msgs = append(msgs, e.Message)
		}
	}
	msg := "the document could not be converted"
	if len(msgs) > 0 {
		msg += ": " + strings.Join(msgs, "; ")
	}
	if len(msg) > maxErrorText {
		msg = strings.ToValidUTF8(msg[:maxErrorText], "")
	}
	return &adapter.StatusError{Status: http.StatusUnprocessableEntity, Code: "document_unprocessable", Message: msg}
}

// walker visits Docling's document tree in reading order and adds each item
// to the pages it appears on.
type walker struct {
	doc    *doclingDoc
	out    *ocrResult
	at     map[int]int
	seen   map[string]bool
	tables int
}

func (w *walker) walk(n node) {
	for _, c := range n.Children {
		if w.seen[c.Ref] {
			continue
		}
		w.seen[c.Ref] = true
		item, kind, ok := w.resolve(c.Ref)
		if !ok {
			continue
		}
		if kind != "groups" {
			w.add(item, kind)
		}
		w.walk(item)
	}
}

// resolve returns the node a reference such as "#/texts/3" points at.
func (w *walker) resolve(ref string) (node, string, bool) {
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	if len(parts) != 2 {
		return node{}, "", false
	}
	i, err := strconv.Atoi(parts[1])
	if err != nil || i < 0 {
		return node{}, "", false
	}
	var list []node
	switch parts[0] {
	case "texts":
		list = w.doc.Texts
	case "tables":
		list = w.doc.Tables
	case "pictures":
		list = w.doc.Pictures
	case "groups":
		list = w.doc.Groups
	}
	if i >= len(list) {
		return node{}, "", false
	}
	return list[i], parts[0], true
}

func (w *walker) add(n node, kind string) {
	var tbl *table
	if kind == "tables" && n.Data != nil {
		t := table{ID: "tbl-" + strconv.Itoa(w.tables), Rows: [][]string{}}
		w.tables++
		for _, row := range n.Data.Grid {
			cells := make([]string, len(row))
			for i, c := range row {
				cells[i] = c.Text
			}
			t.Rows = append(t.Rows, cells)
		}
		t.Markdown = markdownTable(t.Rows)
		tbl = &t
	}
	var added []int
	for _, p := range n.Prov {
		i, ok := w.at[p.PageNo]
		if !ok {
			continue
		}
		pg := &w.out.Pages[i]
		b := box{L: p.BBox.L, T: p.BBox.T, R: p.BBox.R, B: p.BBox.B}
		if p.BBox.CoordOrigin == "BOTTOMLEFT" {
			h := float64(pg.Dimensions.Height)
			b.T, b.B = h-p.BBox.T, h-p.BBox.B
		}
		b = box{L: round2(b.L), T: round2(b.T), R: round2(b.R), B: round2(b.B)}
		text := n.Text
		if tbl != nil {
			text = tbl.Markdown
		}
		pg.Blocks = append(pg.Blocks, block{Type: n.Label, Text: text, BBox: b})
		if tbl != nil && !slices.Contains(added, i) {
			pg.Tables = append(pg.Tables, *tbl)
			added = append(added, i)
		}
	}
}

// markdownTable renders rows as a Markdown table, the first row as its
// header.
func markdownTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	cols := 0
	for _, r := range rows {
		cols = max(cols, len(r))
	}
	cell := strings.NewReplacer("|", `\|`, "\n", " ")
	var b strings.Builder
	line := func(r []string) {
		b.WriteString("|")
		for i := range cols {
			v := ""
			if i < len(r) {
				v = cell.Replace(r[i])
			}
			b.WriteString(" " + v + " |")
		}
		b.WriteString("\n")
	}
	line(rows[0])
	b.WriteString("|" + strings.Repeat(" --- |", cols) + "\n")
	for _, r := range rows[1:] {
		line(r)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
