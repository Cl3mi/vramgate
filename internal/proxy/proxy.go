// Package proxy forwards OpenAI-compatible API requests to the runtime that
// serves the requested model.
package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/trace"
)

// Target is where a model is served and how long a request may take.
type Target struct {
	Endpoint string
	// Timeout bounds the whole exchange, including a streamed response. If it
	// fires mid-stream the client sees a truncated stream.
	Timeout time.Duration
	// Release, if set, is called once when the exchange is over, including
	// the whole streamed response. The resolver counts the request as in
	// flight until then. It runs on the handler goroutine and must not block.
	Release func()
	// Answered, if set, is called once before Release with the status of
	// the answer the client got, when the exchange completed (not when the
	// client went away first or the stream broke off). It runs on the
	// handler goroutine and must not block.
	Answered func(status int)
	// Model, if set, is the model the request was admitted to. An alias can
	// be swapped between Lookup and Ensure; the request is then rewritten
	// again for this model.
	Model catalog.Model
}

// Resolver makes a model ready to serve and says where it is served.
//
// When Ensure returns an error the Target, and its Release, is ignored, so
// the resolver must not count the request as in flight.
type Resolver interface {
	// Lookup returns the catalog entry a model id or alias names, without
	// loading it, or an error wrapping ErrUnknownModel.
	Lookup(name string) (catalog.Model, error)
	Ensure(ctx context.Context, model string) (Target, error)
}

// PhaseSource is optionally implemented by a Resolver that can tell the
// phase a model is in (ready, idle, sleeping, ...), for the admit span.
type PhaseSource interface {
	PhaseOf(id string) string
}

// RewriterSource is optionally implemented by a Resolver whose models may
// need their requests adapted to the runtime's API. The proxy rewrites, and
// so validates, a request before it asks the resolver to load the model, so
// that a malformed request never evicts or starts anything.
type RewriterSource interface {
	// RewriterFor returns the model's adapter as a Rewriter, or nil.
	RewriterFor(m catalog.Model) adapter.Rewriter
}

const (
	defaultMaxBodyBytes   = 16 << 20
	defaultMaxUploadBytes = 25 << 20 // OpenAI's limit for audio uploads
	// defaultMaxDocumentBytes is Mistral's limit for OCR documents.
	defaultMaxDocumentBytes = 50 << 20
	// maxRewrittenResponse bounds a response that an adapter rewrites, which
	// is read whole; maxDocumentResponse that of a document route, whose
	// runtime answer (every page's layout) is larger.
	maxRewrittenResponse = 64 << 20
	maxDocumentResponse  = 256 << 20
	// documentSlack is the room for the JSON around a document's base64.
	documentSlack = 64 << 10
)

// responseLimit is the size limit of a runtime answer an adapter rewrites.
func responseLimit(rt Route) int {
	if rt.Document {
		return maxDocumentResponse
	}
	return maxRewrittenResponse
}

// DirectTransport returns a transport for talking to runtimes. It ignores
// HTTP(S)_PROXY: those settings are for downloads, and inference traffic
// must never leave the host.
func DirectTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}

// Handler proxies API requests to the model named in the request. It serves
// only the paths in Routes, answering 404 for any other, and checks that the
// model serves the route's modality before loading it. Mount it for
// "POST <path>" of every route.
//
// Request bodies are read whole (the model must be known before the
// request can go anywhere): up to 16 MiB of JSON, uploads up to the
// upload limit, and documents up to the document limit, base64 encoded.
type Handler struct {
	resolver  Resolver
	log       *slog.Logger
	maxBody   int64
	maxUpload int64
	maxDoc    int64 // decoded; the body may be its base64 plus documentSlack
	transport http.RoundTripper
	obs       Observer      // nil: none
	tracer    *trace.Tracer // nil: no spans
}

// New returns a proxy handler. See Handler for how to mount it.
func New(r Resolver, log *slog.Logger) *Handler {
	return &Handler{resolver: r, log: log, maxBody: defaultMaxBodyBytes, maxUpload: defaultMaxUploadBytes, maxDoc: defaultMaxDocumentBytes, transport: DirectTransport()}
}

// WithUploadLimit sets the size limit of multipart uploads (default 25 MiB)
// and returns h.
func (h *Handler) WithUploadLimit(n int64) *Handler {
	h.maxUpload = n
	return h
}

// WithDocumentLimit sets the size limit of a document (default 50 MiB),
// before its base64 encoding, and returns h. The adapter checks the
// decoded size; the proxy bounds the request body to the encoded size
// plus 64 KiB. A document request holds about three times the limit in
// memory while it is rewritten.
func (h *Handler) WithDocumentLimit(n int64) *Handler {
	h.maxDoc = n
	return h
}

// WithTracer makes h record a span for every request, with child spans
// for the admission (queue wait and any load it waited for) and the
// runtime call, and returns h. The runtime gets the runtime span's
// traceparent. Without a tracer, the client's traceparent passes through
// unchanged.
func (h *Handler) WithTracer(t *trace.Tracer) *Handler {
	h.tracer = t
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := &recorder{ResponseWriter: w, obs: h.obs, began: time.Now()}
	if h.tracer != nil {
		name := r.Method
		if route, ok := routeFor(r.URL.Path); ok {
			name += " " + route.Path
		}
		parent, _ := trace.ParseTraceparent(r.Header.Get("traceparent"))
		var ctx context.Context
		ctx, rec.span = h.tracer.StartRemote(r.Context(), parent, name, trace.Server)
		rec.span.SetAttr(trace.HTTPMethod, r.Method)
		r = r.WithContext(ctx)
	}
	// Deferred: a stream that breaks off panics with http.ErrAbortHandler.
	defer rec.done(r)
	h.serve(rec, r)
}

// serve handles one request; it sets rec.model once the request names a
// catalog model.
func (h *Handler) serve(rec *recorder, r *http.Request) {
	var w http.ResponseWriter = rec
	route, ok := routeFor(r.URL.Path)
	if !ok {
		WriteError(w, http.StatusNotFound, "not_found", "unknown endpoint")
		return
	}
	rec.span.SetAttr(trace.HTTPRoute, route.Path)
	limit := h.maxBody
	switch {
	case route.Multipart:
		limit = h.maxUpload
	case route.Document:
		limit = int64(base64.StdEncoding.EncodedLen(int(h.maxDoc))) + documentSlack
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large", fmt.Sprintf("request body exceeds %d bytes", limit))
			return
		}
		WriteError(w, http.StatusBadRequest, "invalid_body", "could not read the request body")
		return
	}
	rec.span.SetAttr(trace.HTTPBodySize, len(body))
	name, err := route.model(r.Header.Get("Content-Type"), body)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	model, err := h.resolver.Lookup(name)
	if err != nil {
		h.log.Warn("model not available", "model", name, "err", err)
		writeResolveError(w, err)
		return
	}
	rec.model = model.ID
	// Only now: a name the catalog does not know is free text.
	rec.span.SetAttr(trace.ModelRequested, name)
	if !slices.Contains(route.Modalities, model.Modality) {
		WriteError(w, http.StatusBadRequest, "unsupported_model", fmt.Sprintf("model %s serves %s, not %s", name, model.Modality, route.Path))
		return
	}

	up, err := h.rewrite(route, model, r, body)
	if err != nil {
		writeRewriteError(w, err)
		return
	}

	actx, admit := h.tracer.Start(r.Context(), "vramgate.admit", trace.Internal)
	admit.SetAttr(trace.Model, model.ID)
	if ps, ok := h.resolver.(PhaseSource); ok && admit != nil {
		admit.SetAttr(trace.Phase, ps.PhaseOf(model.ID))
	}
	target, err := h.resolver.Ensure(actx, name)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			h.log.Debug("client went away while resolving model", "model", name)
		} else {
			h.log.Warn("model not available", "model", name, "err", err)
		}
		writeResolveError(w, err)
		if rec.reason != "" {
			admit.SetError(rec.reason)
		} else {
			admit.SetError("canceled")
		}
		admit.End()
		return
	}
	admit.End()
	if target.Release != nil {
		defer target.Release()
	}
	// The alias may have been swapped since Lookup: the request goes to the
	// admitted model, so it is rewritten for that one. Swaps keep the
	// modality, so the route check holds; it is guarded all the same.
	if target.Model.ID != "" && target.Model.ID != model.ID {
		if !slices.Contains(route.Modalities, target.Model.Modality) {
			h.log.Error("model admitted for another modality", "model", name, "admitted", target.Model.ID)
			WriteError(w, http.StatusServiceUnavailable, "model_unavailable", fmt.Sprintf("model %s changed while the request waited; retry", name))
			return
		}
		model = target.Model
		rec.model = model.ID
		if up, err = h.rewrite(route, model, r, body); err != nil {
			writeRewriteError(w, err)
			return
		}
	}
	upstream, err := url.Parse(target.Endpoint)
	if err != nil {
		h.log.Error("invalid runtime endpoint", "model", name, "endpoint", target.Endpoint, "err", err)
		WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if up.Body != nil {
		body = up.Body
	}
	ctx := r.Context()
	if target.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, target.Timeout)
		defer cancel()
	}
	ctx, rec.runtime = h.tracer.Start(ctx, "vramgate.runtime", trace.Client)
	rec.runtime.SetAttr(trace.Model, model.ID)
	rec.runtime.SetAttr(trace.Runtime, model.Runtime)
	runtimeParent := rec.runtime.Context()

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			// The upstream URL is canonical: the client's raw path and query
			// never reach the runtime.
			path := route.Path
			if up.Path != "" {
				path = up.Path
			}
			pr.Out.URL.Path = strings.TrimSuffix(upstream.Path, "/") + path
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = ""
			pr.Out.URL.ForceQuery = false
			if up.ContentType != "" {
				pr.Out.Header.Set("Content-Type", up.ContentType)
			}
			if runtimeParent.Valid() {
				pr.Out.Header.Set("traceparent", runtimeParent.Traceparent())
			}
			if up.Response != nil {
				// the response is rewritten, so it must arrive uncompressed
				pr.Out.Header.Del("Accept-Encoding")
			}
			// client credentials stay at the gateway
			for _, k := range []string{"Authorization", "Cookie", "X-Api-Key", "Api-Key"} {
				pr.Out.Header.Del(k)
			}
			pr.Out.Body = io.NopCloser(bytes.NewReader(body))
			pr.Out.ContentLength = int64(len(body))
			pr.Out.TransferEncoding = nil
		},
		ModifyResponse: func(resp *http.Response) error {
			if up.Response == nil {
				return nil
			}
			if se, ok := up.Errors[resp.StatusCode]; ok {
				_ = resp.Body.Close()
				return &se
			}
			if resp.StatusCode < 200 || resp.StatusCode > 299 {
				openAIError(resp)
				return nil
			}
			if resp.StatusCode != http.StatusOK {
				return nil
			}
			out, err := rewriteResponse(resp, up.Response, responseLimit(route))
			if err == nil && route.Document {
				h.countPages(model.ID, out, rec.runtime)
			}
			return err
		},
		Transport:     h.transport,
		ErrorLog:      slog.NewLogLogger(h.log.Handler(), slog.LevelWarn),
		FlushInterval: -1, // pass server-sent events through as they arrive
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			switch {
			case errors.Is(err, context.Canceled):
				// The client went away; the upstream request is already cancelled.
			case errors.Is(err, context.DeadlineExceeded):
				WriteError(w, http.StatusGatewayTimeout, "timeout", "the model did not answer in time")
			case errors.As(err, new(*adapter.StatusError)):
				var se *adapter.StatusError
				errors.As(err, &se)
				WriteError(w, se.Status, se.Code, se.Message)
			default:
				h.log.Error("runtime request failed", "model", name, "err", err)
				WriteError(w, http.StatusBadGateway, "upstream_error", "the model runtime failed to answer")
			}
		},
	}
	rp.ServeHTTP(w, r.WithContext(ctx))
	if rec.status >= http.StatusBadRequest {
		rec.setReason("upstream_error") // the runtime's own error status
	}
	if rec.runtime != nil {
		if rec.status != 0 {
			rec.runtime.SetAttr(trace.HTTPStatus, rec.status)
		}
		if rec.reason != "" {
			rec.runtime.SetError(rec.reason)
		}
		rec.runtime.End()
		rec.runtime = nil
	}
	if target.Answered != nil && rec.status != 0 {
		target.Answered(rec.status)
	}
}

// rewrite adapts the request to the runtime of model, if its adapter
// rewrites requests. A zero Upstream sends the request unchanged.
func (h *Handler) rewrite(route Route, model catalog.Model, r *http.Request, body []byte) (adapter.Upstream, error) {
	src, ok := h.resolver.(RewriterSource)
	if !ok {
		return adapter.Upstream{}, nil
	}
	rw := src.RewriterFor(model)
	if rw == nil {
		return adapter.Upstream{}, nil
	}
	return rw.Rewrite(route.Path, model, r, body)
}

// writeRewriteError answers a request whose rewrite failed: 413 for
// content over a limit, the status of an adapter.StatusError, else 400.
func writeRewriteError(w http.ResponseWriter, err error) {
	var se *adapter.StatusError
	switch {
	case errors.Is(err, adapter.ErrTooLarge):
		WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large", err.Error())
	case errors.As(err, &se):
		WriteError(w, se.Status, se.Code, se.Message)
	default:
		WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	}
}

// countPages reports the pages a document response says it processed
// (usage_info.pages_processed) to the observer and on the runtime span.
func (h *Handler) countPages(model string, body []byte, span *trace.Span) {
	var r struct {
		UsageInfo struct {
			PagesProcessed int `json:"pages_processed"`
		} `json:"usage_info"`
	}
	if json.Unmarshal(body, &r) != nil || r.UsageInfo.PagesProcessed <= 0 {
		return
	}
	span.SetAttr(trace.Pages, r.UsageInfo.PagesProcessed)
	if po, ok := h.obs.(PageObserver); ok {
		po.Pages(model, r.UsageInfo.PagesProcessed)
	}
}

// rewriteResponse replaces the body of resp with what rewrite makes of it,
// reading at most limit bytes, and returns the new body.
func rewriteResponse(resp *http.Response, rewrite func([]byte) ([]byte, error), limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(data) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	out, err := rewrite(data)
	if err != nil {
		return nil, fmt.Errorf("rewrite response: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	resp.TransferEncoding = nil
	return out, nil
}

// maxErrorMessage bounds the runtime's error text that is passed on.
const maxErrorMessage = 1024

// openAIError replaces the body of a failed runtime response with an error
// in the OpenAI format, keeping the status. The message is the runtime's
// "error" field if its body is JSON with one, else the start of the body.
func openAIError(resp *http.Response) {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	msg := strings.TrimSpace(string(data))
	var f struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &f) == nil && len(f.Error) > 0 {
		var s string
		var o struct {
			Message string `json:"message"`
		}
		switch {
		case json.Unmarshal(f.Error, &s) == nil:
			msg = s
		case json.Unmarshal(f.Error, &o) == nil && o.Message != "":
			msg = o.Message
		}
	}
	if len(msg) > maxErrorMessage {
		msg = strings.ToValidUTF8(msg[:maxErrorMessage], "")
	}
	if msg == "" {
		msg = "the model runtime answered " + resp.Status
	}
	typ := "invalid_request_error"
	if resp.StatusCode >= http.StatusInternalServerError {
		typ = "server_error"
	}
	out, _ := json.Marshal(errorBody{Error: errorDetail{Message: msg, Type: typ, Code: "upstream_error"}})
	resp.Body = io.NopCloser(bytes.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Del("Content-Encoding")
	resp.TransferEncoding = nil
}
