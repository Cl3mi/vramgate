package fakeruntime

import "net/http"

// convertFile answers docling-serve's /v1/convert/file with a two-page
// document, whatever the file: page 1 a line of text, page 2 a table with
// the row "fake | 42". Its Markdown separates the pages with the request's
// md_page_break_placeholder, as Docling does.
func convertFile(w http.ResponseWriter, r *http.Request, c Config) {
	if err := r.ParseMultipartForm(64 << 20); err != nil || r.MultipartForm.File["files"] == nil {
		http.Error(w, `{"detail":"files is required"}`, http.StatusUnprocessableEntity)
		return
	}
	if c.DoclingFail == "pages" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"detail":"Internal processing error."}`))
		return
	}
	status, errs := "success", []any{}
	if c.DoclingFail == "partial" {
		status = "partial_success"
		errs = []any{map[string]any{"error_message": "Page 2 failed to parse.", "category": "backend_failure", "page_no": 2}}
	}
	br := r.FormValue("md_page_break_placeholder")
	prov := func(page int, l, t, rr, b float64) []any {
		return []any{map[string]any{"page_no": page, "bbox": map[string]any{"l": l, "t": t, "r": rr, "b": b, "coord_origin": "BOTTOMLEFT"}}}
	}
	cell := func(text string) map[string]any { return map[string]any{"text": text} }
	page := func(n int) map[string]any {
		return map[string]any{"page_no": n, "size": map[string]any{"width": 595.0, "height": 842.0}}
	}
	writeJSON(w, map[string]any{
		"document": map[string]any{
			"filename":   "document.pdf",
			"md_content": "fake page 1\n\n" + br + "\n\n| name | value |\n|------|-------|\n| fake | 42 |",
			"json_content": map[string]any{
				"body":      map[string]any{"children": []any{map[string]any{"$ref": "#/texts/0"}, map[string]any{"$ref": "#/tables/0"}}},
				"furniture": map[string]any{"children": []any{}},
				"groups":    []any{}, "pictures": []any{},
				"texts": []any{map[string]any{"label": "text", "text": "fake page 1", "prov": prov(1, 72, 770, 200, 750)}},
				"tables": []any{map[string]any{"label": "table", "prov": prov(2, 50, 790, 540, 700),
					"data": map[string]any{"grid": [][]any{{cell("name"), cell("value")}, {cell("fake"), cell("42")}}}}},
				"pages": map[string]any{"1": page(1), "2": page(2)},
			},
		},
		"status": status, "errors": errs, "processing_time": 0.01,
	})
}
