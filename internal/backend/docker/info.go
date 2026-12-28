package docker

import (
	"context"
	"net/http"
)

// APIVersion is the Docker Engine API version the client speaks (Docker 26
// or later).
const APIVersion = "1.45"

// Version is what GET /version says about the Docker Engine.
type Version struct {
	Version       string `json:"Version"`
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string `json:"MinAPIVersion"`
}

// Version asks the Engine for its version (vramgate doctor). An Engine
// older than APIVersion answers 400 (the client's version "is too new"),
// as does one that no longer serves it ("is too old"). The orchestrator
// never calls it, so the compose stack's socket proxy refuses it (403).
func (c *Client) Version(ctx context.Context) (Version, error) {
	var v Version
	err := c.do(ctx, http.MethodGet, "/version", nil, nil, &v)
	return v, err
}

// HasImage reports whether the image ref is present locally, without
// pulling it.
func (c *Client) HasImage(ctx context.Context, ref string) (bool, error) {
	err := c.do(ctx, http.MethodGet, "/images/"+canonicalRef(ref)+"/json", nil, nil, nil)
	switch {
	case err == nil:
		return true, nil
	case isStatus(err, http.StatusNotFound):
		return false, nil
	}
	return false, err
}
