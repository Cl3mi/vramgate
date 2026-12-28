// Package admin serves the admin API on a Unix socket and is its client.
// There is no network listener for admin operations: access is controlled by
// the socket's file mode, and every action is audited with the caller's uid.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Cl3mi/vramgate/internal/audit"
	"github.com/Cl3mi/vramgate/internal/health"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
)

// Controller is what the admin API drives; *scheduler.Manager implements it.
type Controller interface {
	Status() scheduler.Snapshot
	Activate(ctx context.Context, id string, mode state.Mode) error
	Deactivate(ctx context.Context, id string) error
	Swap(ctx context.Context, alias, from, to string) error
	Standby(ctx context.Context, id string) error
}

// HealthSource computes the aggregate health that GET /v1/health reports.
// It is separate from Controller: health spans more than the scheduler
// (certificates, mTLS mode).
type HealthSource interface {
	Health() health.Report
}

// Listen creates the admin socket at path with mode 0660. The socket takes
// the server's group (or its directory's, if that is setgid): vramgate in
// the Compose stack, whose members may administer. A stale socket from a
// previous run is replaced; any other file at path is an error.
func Listen(ctx context.Context, path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("admin socket dir: %w", err)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("admin socket %s: exists and is not a socket", path)
		}
		// Only a stale socket (nobody listening) may be replaced.
		conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
		if err == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("admin socket %s: another vramgate is running", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("admin socket %s: %w", path, err)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("admin socket %s: %w", path, err)
		}
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("admin socket: %w", err)
	}
	if err := os.Chmod(path, 0o660); err != nil { //nolint:gosec // G302: members of the socket's group may administer
		_ = ln.Close()
		return nil, fmt.Errorf("admin socket: %w", err)
	}
	return ln, nil
}

// maxBody caps admin request bodies; they are a few bytes of JSON.
const maxBody = 4 << 10

type uidKey struct{}

// NewServer returns the HTTP server for the admin socket. A nil h reports
// health ok.
func NewServer(c Controller, h HealthSource, log *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           newHandler(c, h, log),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       60 * time.Second,
		// No WriteTimeout: Activate blocks for the whole model load.
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, uidKey{}, peerUID(conn))
		},
	}
}

func uid(r *http.Request) int {
	if v, ok := r.Context().Value(uidKey{}).(int); ok {
		return v
	}
	return -1
}

type activateBody struct {
	Mode state.Mode `json:"mode"`
}

type swapBody struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type errorBody struct {
	Error string `json:"error"`
}

func newHandler(c Controller, h HealthSource, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		r := health.Report{Status: health.OK}
		if h != nil {
			r = h.Health()
		}
		writeJSON(w, http.StatusOK, r)
	})
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, c.Status())
	})
	mux.HandleFunc("POST /v1/models/{id}/activate", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var body activateBody
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&body); err != nil || (body.Mode != state.Pinned && body.Mode != state.OnDemand) {
			bad := errors.New(`body must be {"mode": "pinned"|"on-demand"}`)
			audit.Record(log, uid(r), "activate", id, bad)
			writeJSON(w, http.StatusBadRequest, errorBody{Error: bad.Error()})
			return
		}
		err := c.Activate(r.Context(), id, body.Mode)
		audit.Record(log, uid(r), "activate:"+string(body.Mode), id, err)
		writeResult(w, err)
	})
	mux.HandleFunc("POST /v1/models/{id}/deactivate", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		err := c.Deactivate(r.Context(), id)
		audit.Record(log, uid(r), "deactivate", id, err)
		writeResult(w, err)
	})
	mux.HandleFunc("POST /v1/models/{id}/standby", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		err := c.Standby(r.Context(), id)
		audit.Record(log, uid(r), "standby", id, err)
		writeResult(w, err)
	})
	mux.HandleFunc("POST /v1/aliases/{alias}/swap", func(w http.ResponseWriter, r *http.Request) {
		alias := r.PathValue("alias")
		var body swapBody
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&body); err != nil || body.From == "" || body.To == "" {
			bad := errors.New(`body must be {"from": "<id>", "to": "<id>"}`)
			audit.Record(log, uid(r), "swap", alias, bad)
			writeJSON(w, http.StatusBadRequest, errorBody{Error: bad.Error()})
			return
		}
		err := c.Swap(r.Context(), alias, body.From, body.To)
		audit.Record(log, uid(r), "swap", fmt.Sprintf("%s: %s -> %s", alias, body.From, body.To), err)
		writeResult(w, err)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, errorBody{Error: "unknown endpoint"})
	})
	return mux
}

func writeResult(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, struct{}{})
	case errors.Is(err, scheduler.ErrUnknown):
		writeJSON(w, http.StatusNotFound, errorBody{Error: err.Error()})
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusGatewayTimeout, errorBody{Error: err.Error()})
	case errors.Is(err, scheduler.ErrFailed), errors.Is(err, scheduler.ErrSleepFailed), errors.Is(err, scheduler.ErrSwapFailed):
		writeJSON(w, http.StatusBadGateway, errorBody{Error: err.Error()})
	case errors.Is(err, proxy.ErrUnavailable), errors.Is(err, scheduler.ErrQueueFull):
		writeJSON(w, http.StatusServiceUnavailable, errorBody{Error: err.Error()})
	default:
		writeJSON(w, http.StatusConflict, errorBody{Error: err.Error()})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
