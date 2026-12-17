// Package adapter defines how vramgate drives one kind of inference server.
package adapter

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

// Adapter turns catalog entries into runtime containers.
type Adapter interface {
	// ContainerSpec returns the container that serves m from modelDir. The
	// caller sets Name and Labels.
	ContainerSpec(m catalog.Model, modelDir string) (backend.Spec, error)
	// Ready reports whether the runtime at endpoint can take requests.
	Ready(ctx context.Context, hc *http.Client, endpoint string) bool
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
