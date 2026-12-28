package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/Cl3mi/vramgate/internal/health"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
)

// Client talks to the admin socket of a running vramgate.
type Client struct {
	http *http.Client
	path string
}

// APIError is an error answer from the admin API.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return e.Message }

// NewClient returns a client for the admin socket at path.
func NewClient(path string) *Client {
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}
	return &Client{http: &http.Client{Transport: tr}, path: path}
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://vramgate"+path, rd)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return c.dialError(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e errorBody
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return &APIError{Status: resp.StatusCode, Message: e.Error}
		}
		return &APIError{Status: resp.StatusCode, Message: "admin API: " + resp.Status}
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// dialError drops the url.Error wrapper (its URL is made up) and explains the
// common socket failures.
func (c *Client) dialError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("permission denied on admin socket %s: add your user to %s", c.path, socketGroup(c.path))
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("admin socket: %w (is `vramgate serve` running?)", err)
	}
	return fmt.Errorf("admin socket: %w", err)
}

// socketGroup names the group that may use the socket at path: the group of
// the socket, or of its directory when the socket cannot be seen. The socket
// takes the group of the server process (vramgate in the Compose stack).
func socketGroup(path string) string {
	for _, p := range []string{path, filepath.Dir(path)} {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			break
		}
		gid := strconv.FormatUint(uint64(st.Gid), 10)
		if g, err := user.LookupGroupId(gid); err == nil {
			return "its group " + g.Name
		}
		return "its group (gid " + gid + ")"
	}
	return "the group of the socket"
}

// Status returns the scheduler snapshot.
func (c *Client) Status(ctx context.Context) (scheduler.Snapshot, error) {
	var s scheduler.Snapshot
	err := c.do(ctx, http.MethodGet, "/v1/status", nil, &s)
	return s, err
}

// Health returns the aggregate health of the server.
func (c *Client) Health(ctx context.Context) (health.Report, error) {
	var r health.Report
	err := c.do(ctx, http.MethodGet, "/v1/health", nil, &r)
	return r, err
}

// Activate pins a model or makes it on-demand.
func (c *Client) Activate(ctx context.Context, id string, mode state.Mode) error {
	return c.do(ctx, http.MethodPost, "/v1/models/"+url.PathEscape(id)+"/activate", activateBody{Mode: mode}, nil)
}

// Deactivate stops serving a model.
func (c *Client) Deactivate(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/v1/models/"+url.PathEscape(id)+"/deactivate", nil, nil)
}

// Standby puts an idle model to sleep; it returns once the model is asleep.
func (c *Client) Standby(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/v1/models/"+url.PathEscape(id)+"/standby", nil, nil)
}

// Swap points alias at to instead of from.
func (c *Client) Swap(ctx context.Context, alias, from, to string) error {
	return c.do(ctx, http.MethodPost, "/v1/aliases/"+url.PathEscape(alias)+"/swap", swapBody{From: from, To: to}, nil)
}
