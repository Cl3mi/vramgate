// Package docker implements backend.Backend on the Docker Engine API. It
// speaks the HTTP API directly instead of using the Docker SDK and needs only
// the container and image endpoints, so it works behind a restrictive
// docker-socket-proxy.
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const apiVersion = "v" + APIVersion

// APIError is a non-2xx answer of the Docker Engine API.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("docker API: %d: %s", e.Status, e.Message)
}

func isStatus(err error, status int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == status
}

// Client is a minimal Docker Engine API client.
type Client struct {
	http *http.Client
	base string
}

// NewClient connects to host, either unix:///path/to/docker.sock or tcp://host:port.
func NewClient(host string) (*Client, error) {
	u, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("parse docker host: %w", err)
	}
	switch u.Scheme {
	case "unix":
		sock := u.Path
		tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}
		return &Client{http: &http.Client{Transport: tr}, base: "http://docker/" + apiVersion}, nil
	case "tcp", "http":
		return &Client{http: &http.Client{}, base: "http://" + u.Host + "/" + apiVersion}, nil
	default:
		return nil, fmt.Errorf("unsupported docker host scheme %q (want unix:// or tcp://)", u.Scheme)
	}
}

// stream sends a request and returns the body of a 2xx response.
func (c *Client) stream(ctx context.Context, method, path string, query url.Values, body any) (io.ReadCloser, error) {
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(data)
	}
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker API %s %s: %w", method, path, err)
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		defer func() { _ = resp.Body.Close() }()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &e) != nil || e.Message == "" {
			e.Message = strings.TrimSpace(string(data))
		}
		return nil, &APIError{Status: resp.StatusCode, Message: e.Message}
	}
	return resp.Body, nil
}

// do sends a request and decodes a JSON answer into out unless out is nil.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	rc, err := c.stream(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	if out == nil {
		_, _ = io.Copy(io.Discard, rc)
		return nil
	}
	return json.NewDecoder(rc).Decode(out)
}
