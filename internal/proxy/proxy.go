// Package proxy forwards OpenAI-compatible API requests to the runtime that
// serves the requested model.
package proxy

import (
	"bytes"
	"context"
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
	// Model is the catalog entry that serves the request.
	Model catalog.Model
	// Rewriter, if set, adapts the request to the runtime's API.
	Rewriter adapter.Rewriter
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

const (
	defaultMaxBodyBytes   = 16 << 20
	defaultMaxUploadBytes = 25 << 20 // OpenAI's limit for audio uploads
	// maxRewrittenResponse bounds a response that an adapter rewrites, which
	// is read whole.
	maxRewrittenResponse = 64 << 20
)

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
// request can go anywhere): up to 16 MiB of JSON, and uploads up to the
// upload limit.
type Handler struct {
	resolver  Resolver
	log       *slog.Logger
	maxBody   int64
	maxUpload int64
	transport http.RoundTripper
}

// New returns a proxy handler. See Handler for how to mount it.
func New(r Resolver, log *slog.Logger) *Handler {
	return &Handler{resolver: r, log: log, maxBody: defaultMaxBodyBytes, maxUpload: defaultMaxUploadBytes, transport: DirectTransport()}
}

// WithUploadLimit sets the size limit of multipart uploads (default 25 MiB)
// and returns h.
func (h *Handler) WithUploadLimit(n int64) *Handler {
	h.maxUpload = n
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route, ok := routeFor(r.URL.Path)
	if !ok {
		WriteError(w, http.StatusNotFound, "not_found", "unknown endpoint")
		return
	}
	limit := h.maxBody
	if route.Multipart {
		limit = h.maxUpload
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
	if !slices.Contains(route.Modalities, model.Modality) {
		WriteError(w, http.StatusBadRequest, "unsupported_model", fmt.Sprintf("model %s serves %s, not %s", name, model.Modality, route.Path))
		return
	}

	target, err := h.resolver.Ensure(r.Context(), name)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			h.log.Debug("client went away while resolving model", "model", name)
		} else {
			h.log.Warn("model not available", "model", name, "err", err)
		}
		writeResolveError(w, err)
		return
	}
	if target.Release != nil {
		defer target.Release()
	}
	upstream, err := url.Parse(target.Endpoint)
	if err != nil {
		h.log.Error("invalid runtime endpoint", "model", name, "endpoint", target.Endpoint, "err", err)
		WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	var up adapter.Upstream
	if target.Rewriter != nil {
		if up, err = target.Rewriter.Rewrite(route.Path, target.Model, r, body); err != nil {
			WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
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

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			if up.Path != "" {
				pr.Out.URL.Path = strings.TrimSuffix(upstream.Path, "/") + up.Path
				pr.Out.URL.RawPath = ""
			}
			if up.ContentType != "" {
				pr.Out.Header.Set("Content-Type", up.ContentType)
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
			if up.Response == nil || resp.StatusCode != http.StatusOK {
				return nil
			}
			return rewriteResponse(resp, up.Response)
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
			default:
				h.log.Error("runtime request failed", "model", name, "err", err)
				WriteError(w, http.StatusBadGateway, "upstream_error", "the model runtime failed to answer")
			}
		},
	}
	rp.ServeHTTP(w, r.WithContext(ctx))
}

// rewriteResponse replaces the body of resp with what rewrite makes of it.
func rewriteResponse(resp *http.Response, rewrite func([]byte) ([]byte, error)) error {
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRewrittenResponse+1))
	_ = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if len(data) > maxRewrittenResponse {
		return fmt.Errorf("response exceeds %d bytes", maxRewrittenResponse)
	}
	out, err := rewrite(data)
	if err != nil {
		return fmt.Errorf("rewrite response: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	resp.TransferEncoding = nil
	return nil
}
