// Package adapter defines how vramgate drives one kind of inference server.
package adapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

// ErrIncompleteStore means the store entry of a model lacks something the
// runtime needs besides the verified files (such as the Hugging Face cache
// view); `vramgate models pull` adds it.
var ErrIncompleteStore = errors.New("model store entry is incomplete")

// ErrTooLarge is returned (wrapped) by a Rewriter for a request whose
// content exceeds a limit only the adapter can check, such as the decoded
// size of an inline document: the client gets 413.
var ErrTooLarge = errors.New("request content too large")

// StatusError is an error with the status and the OpenAI error code the
// client gets, for a failure an adapter can name better than the proxy.
type StatusError struct {
	Status  int
	Code    string
	Message string
}

func (e *StatusError) Error() string { return e.Message }

// Params are facts about the node that a container spec may depend on.
// They must be stable across restarts: the scheduler adopts a running
// runtime only if its spec, hash included, is unchanged.
type Params struct {
	// TotalMiB is the GPU's total memory, or the VRAM budget when vramgate
	// runs without a GPU reader (--gpu none).
	TotalMiB int
	// TotalMeasured is true when TotalMiB was read from the GPU, false when
	// it is the budget. An adapter that sizes the runtime as a fraction of
	// the real GPU must refuse an unmeasured total.
	TotalMeasured bool
}

// Adapter turns catalog entries into runtime containers.
type Adapter interface {
	// ContainerSpec returns the container that serves m from modelDir. The
	// caller sets Name and Labels.
	ContainerSpec(m catalog.Model, modelDir string, p Params) (backend.Spec, error)
	// Ready reports whether the runtime at endpoint can take requests.
	Ready(ctx context.Context, hc *http.Client, endpoint string) bool
}

// Upstream says how the proxy sends one request to the runtime. Zero fields
// keep the client's request as it is.
type Upstream struct {
	// Path replaces the request path, e.g. "/rerank" for "/v1/rerank".
	Path string
	// Body replaces the request body; nil keeps it.
	Body []byte
	// ContentType replaces the Content-Type header.
	ContentType string
	// Response, if set, rewrites the body of a 200 response, which the proxy
	// then reads whole instead of streaming it. An error answers the client
	// with 502, or with the status of a *StatusError.
	Response func(body []byte) ([]byte, error)
	// Errors replaces error statuses of the runtime, for a runtime whose
	// error answers say less than the adapter knows: the client gets the
	// StatusError instead. Only with Response.
	Errors map[int]StatusError
}

// Rewriter is implemented by adapters whose runtime API differs from the
// API the gateway offers on a route. route is the gateway path
// ("/v1/rerank"), body the client's request body. A returned error means the
// request is invalid: the client gets 400 with its message. Adapters without
// a Rewriter get every request unchanged, on the same path.
type Rewriter interface {
	Rewrite(route string, m catalog.Model, r *http.Request, body []byte) (Upstream, error)
}

// Sleeper is implemented by adapters whose runtime can release most of its
// VRAM while staying warm (vLLM sleep mode), so waking is much faster than
// loading.
type Sleeper interface {
	// Sleep releases the VRAM; it returns once the runtime is asleep.
	Sleep(ctx context.Context, hc *http.Client, endpoint string) error
	// Wake restores the runtime; it returns once it can take requests.
	Wake(ctx context.Context, hc *http.Client, endpoint string) error
	// Asleep reports whether the runtime is healthy and asleep, so that one
	// found asleep at startup is adopted as sleeping.
	Asleep(ctx context.Context, hc *http.Client, endpoint string) bool
}

// Registry maps catalog runtime names to adapters.
type Registry map[string]Adapter

// For returns the adapter for m's runtime.
func (r Registry) For(m catalog.Model) (Adapter, error) {
	a, ok := r[m.Runtime]
	if !ok {
		return nil, fmt.Errorf("no adapter for runtime %q (model %s)", m.Runtime, m.ID)
	}
	return a, nil
}

// HealthOK reports whether GET url answers 200 OK.
func HealthOK(ctx context.Context, hc *http.Client, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode == http.StatusOK
}
