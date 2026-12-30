package proxy

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/trace"
)

// docRewriter stands in for the docling adapter: it maps the runtime's 500
// to a 422 and passes the runtime's answer through as the response, or
// fails with respErr.
type docRewriter struct {
	err     error
	respErr error
}

func (d docRewriter) Rewrite(string, catalog.Model, *http.Request, []byte) (adapter.Upstream, error) {
	if d.err != nil {
		return adapter.Upstream{}, d.err
	}
	return adapter.Upstream{
		Path: "/convert",
		Response: func(b []byte) ([]byte, error) {
			if d.respErr != nil {
				return nil, d.respErr
			}
			return b, nil
		},
		Errors: map[int]adapter.StatusError{500: {Status: 422, Code: "document_unprocessable", Message: "the document could not be converted"}},
	}, nil
}

type pagesObserver struct {
	fakeObserver
	pmu   sync.Mutex
	pages []string
}

func (o *pagesObserver) Pages(model string, n int) {
	o.pmu.Lock()
	defer o.pmu.Unlock()
	o.pages = append(o.pages, fmt.Sprintf("%s:%d", model, n))
}

func docServer(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
}

func docResolver(endpoint string, rw adapter.Rewriter) *fakeResolver {
	return &fakeResolver{
		model:    catalog.Model{ID: "d", Runtime: "docling", Modality: catalog.ModalityDocument},
		rewriter: rw,
		target:   Target{Endpoint: endpoint, Timeout: time.Minute},
	}
}

func TestDocumentRoute(t *testing.T) {
	rt, ok := routeFor("/v1/ocr")
	if !ok || !rt.Document || rt.Multipart || !slices.Equal(rt.Modalities, []catalog.Modality{catalog.ModalityDocument}) {
		t.Fatalf("route %+v %v", rt, ok)
	}
	if _, ok := routeFor("/ocr"); ok {
		t.Error("/ocr is routed")
	}
	chat := &fakeResolver{model: catalog.Model{ID: "c", Modality: catalog.ModalityChat}}
	if rec := postTo(t, New(chat, discard), "/v1/ocr", "application/json", []byte(`{"model":"c"}`)); rec.Code != 400 || errorCode(t, rec) != "unsupported_model" {
		t.Errorf("chat model on /v1/ocr: %d %s", rec.Code, rec.Body)
	}
	doc := docResolver("http://127.0.0.1:1", docRewriter{})
	if rec := postTo(t, New(doc, discard), "/v1/chat/completions", "application/json", []byte(`{"model":"d"}`)); rec.Code != 400 || errorCode(t, rec) != "unsupported_model" {
		t.Errorf("document model on chat: %d %s", rec.Code, rec.Body)
	}
	if len(chat.calls)+len(doc.calls) != 0 {
		t.Error("a model was loaded for a refused request")
	}
}

// padded is a JSON body naming model d of exactly n bytes.
func padded(n int) []byte {
	head := `{"model":"d","pad":"`
	return []byte(head + strings.Repeat("x", n-len(head)-2) + `"}`)
}

func TestDocumentBodyLimit(t *testing.T) {
	up := docServer(200, `{}`)
	defer up.Close()
	limit := base64.StdEncoding.EncodedLen(100) + 64<<10
	h := New(docResolver(up.URL, docRewriter{}), discard).WithDocumentLimit(100)
	if rec := postTo(t, h, "/v1/ocr", "application/json", padded(limit)); rec.Code != 200 {
		t.Errorf("body at the limit: %d %s", rec.Code, rec.Body)
	}
	if rec := postTo(t, h, "/v1/ocr", "application/json", padded(limit+1)); rec.Code != 413 || errorCode(t, rec) != "request_too_large" {
		t.Errorf("body over the limit: %d %s", rec.Code, rec.Body)
	}
	// The JSON limit of other routes does not apply.
	h = New(docResolver(up.URL, docRewriter{}), discard).WithDocumentLimit(50 << 20)
	h.maxBody = 10
	if rec := postTo(t, h, "/v1/ocr", "application/json", padded(1000)); rec.Code != 200 {
		t.Errorf("document over the JSON limit: %d %s", rec.Code, rec.Body)
	}
}

func TestDocumentErrors(t *testing.T) {
	ok := docServer(200, `{"usage_info":{"pages_processed":2}}`)
	defer ok.Close()
	failing := docServer(500, `{"detail":"Internal processing error."}`)
	defer failing.Close()
	for _, tc := range []struct {
		name     string
		endpoint string
		rw       docRewriter
		status   int
		code     string
	}{
		{"too large", ok.URL, docRewriter{err: fmt.Errorf("%w: the document exceeds 9 bytes", adapter.ErrTooLarge)}, 413, "request_too_large"},
		{"bad request", ok.URL, docRewriter{err: fmt.Errorf("pages must be contiguous")}, 400, "invalid_request"},
		{"runtime 500", failing.URL, docRewriter{}, 422, "document_unprocessable"},
		{"timeout", ok.URL, docRewriter{respErr: &adapter.StatusError{Status: 504, Code: "timeout", Message: "not in time"}}, 504, "timeout"},
		{"plain response error", ok.URL, docRewriter{respErr: fmt.Errorf("bad")}, 502, "upstream_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := &pagesObserver{}
			h := New(docResolver(tc.endpoint, tc.rw), discard).WithObserver(obs)
			rec := postTo(t, h, "/v1/ocr", "application/json", []byte(`{"model":"d"}`))
			if rec.Code != tc.status || errorCode(t, rec) != tc.code {
				t.Fatalf("got %d %s, want %d %s", rec.Code, rec.Body, tc.status, tc.code)
			}
			if len(obs.requests) != 1 || obs.requests[0].reason != tc.code {
				t.Errorf("observed %+v, want reason %s", obs.requests, tc.code)
			}
			if len(obs.pages) != 0 {
				t.Errorf("pages counted for a failure: %v", obs.pages)
			}
		})
	}
}

func TestDocumentPages(t *testing.T) {
	up := docServer(200, `{"pages":[{},{}],"usage_info":{"pages_processed":2,"doc_size_bytes":5}}`)
	defer up.Close()
	obs := &pagesObserver{}
	sp := &spans{}
	h := New(docResolver(up.URL, docRewriter{}), discard).WithObserver(obs).WithTracer(trace.New(sp))
	if rec := postTo(t, h, "/v1/ocr", "application/json", []byte(`{"model":"d"}`)); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if !slices.Equal(obs.pages, []string{"d:2"}) {
		t.Errorf("pages %v, want [d:2]", obs.pages)
	}
	if got := attrOf(sp.byName(t)["vramgate.runtime"], trace.Pages); got != int64(2) {
		t.Errorf("runtime span pages = %v, want 2", got)
	}
}

func TestDocumentResponseCap(t *testing.T) {
	if responseLimit(Route{Document: true}) != 256<<20 || responseLimit(Route{}) != 64<<20 {
		t.Fatalf("limits %d %d", responseLimit(Route{Document: true}), responseLimit(Route{}))
	}
}
