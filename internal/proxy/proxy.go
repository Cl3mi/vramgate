// Package proxy forwards OpenAI-compatible API requests to the runtime that
// serves the requested model.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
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
}

// Resolver makes a model ready to serve and says where it is served.
//
// When Ensure returns an error the Target, and its Release, is ignored, so
// the resolver must not count the request as in flight.
type Resolver interface {
	Ensure(ctx context.Context, model string) (Target, error)
}

const defaultMaxBodyBytes = 16 << 20

// DirectTransport returns a transport for talking to runtimes. It ignores
// HTTP(S)_PROXY: those settings are for downloads, and inference traffic
// must never leave the host.
func DirectTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}

// Handler proxies JSON API requests to the model named in the body. It does
// no path or method filtering, so mount it only under "POST /v1/"; any path
// it receives is forwarded to the runtime.
type Handler struct {
	resolver  Resolver
	log       *slog.Logger
	maxBody   int64
	transport http.RoundTripper
}

// New returns a proxy handler. See Handler for how to mount it.
func New(r Resolver, log *slog.Logger) *Handler {
	return &Handler{resolver: r, log: log, maxBody: defaultMaxBodyBytes, transport: DirectTransport()}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large", fmt.Sprintf("request body exceeds %d bytes", h.maxBody))
			return
		}
		WriteError(w, http.StatusBadRequest, "invalid_body", "could not read the request body")
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" {
		WriteError(w, http.StatusBadRequest, "invalid_request", `request body must be JSON with a "model" field`)
		return
	}

	target, err := h.resolver.Ensure(r.Context(), req.Model)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			h.log.Debug("client went away while resolving model", "model", req.Model)
		} else {
			h.log.Warn("model not available", "model", req.Model, "err", err)
		}
		writeResolveError(w, err)
		return
	}
	if target.Release != nil {
		defer target.Release()
	}
	upstream, err := url.Parse(target.Endpoint)
	if err != nil {
		h.log.Error("invalid runtime endpoint", "model", req.Model, "endpoint", target.Endpoint, "err", err)
		WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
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
			// client credentials stay at the gateway
			for _, k := range []string{"Authorization", "Cookie", "X-Api-Key", "Api-Key"} {
				pr.Out.Header.Del(k)
			}
			pr.Out.Body = io.NopCloser(bytes.NewReader(body))
			pr.Out.ContentLength = int64(len(body))
			pr.Out.TransferEncoding = nil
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
				h.log.Error("runtime request failed", "model", req.Model, "err", err)
				WriteError(w, http.StatusBadGateway, "upstream_error", "the model runtime failed to answer")
			}
		},
	}
	rp.ServeHTTP(w, r.WithContext(ctx))
}
