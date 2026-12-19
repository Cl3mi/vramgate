package sidecar

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/pki"
)

// flakyListener fails its first fails Accepts with err, as a listener out
// of file descriptors does, then behaves.
type flakyListener struct {
	net.Listener
	mu    sync.Mutex
	fails int
	err   error
}

func (l *flakyListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.fails > 0 {
		l.fails--
		l.mu.Unlock()
		return nil, l.err
	}
	l.mu.Unlock()
	return l.Listener.Accept()
}

// serveOn runs a proxy of cfg on the given listeners (one per route) and
// returns Serve's result channel; cleanup shuts it down.
func serveOn(t *testing.T, cfg Config, lns ...net.Listener) (*Proxy, <-chan error) {
	t.Helper()
	cfg.Log = discard
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p.lns = lns
	served := make(chan error, 1)
	go func() { served <- p.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	return p, served
}

func loopbackListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// TestAcceptRetriesTransientErrors: EMFILE and friends are not Timeout()
// errors; the route must back off and keep accepting, as net/http does.
func TestAcceptRetriesTransientErrors(t *testing.T) {
	p := newTestPKI(t)
	upstream := httpUpstream(t)
	for name, err := range map[string]error{
		"EMFILE":       &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.EMFILE)},
		"ECONNABORTED": &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.ECONNABORTED)},
		"plain":        errors.New("something odd"),
	} {
		t.Run(name, func(t *testing.T) {
			ln := &flakyListener{Listener: loopbackListener(t), fails: 4, err: err}
			srv, served := serveOn(t, Config{Routes: []Route{{Role: Server, Listen: ln.Addr().String(), Upstream: upstream, Allow: []string{"caddy"}}},
				Source: p.source(t, "litellm"), Mode: pki.Required}, ln)
			_, front := start(t, p.source(t, "caddy"), pki.Required, Route{Role: Client, Upstream: ln.Addr().String(), Expect: "litellm"})
			if body, err := httpGet("http://" + front + "/stream"); err != nil || body == "" {
				t.Fatalf("after %s accept errors: %q, %v", name, body, err)
			}
			select {
			case err := <-served:
				t.Fatalf("Serve returned %v on a transient accept error", err)
			default:
			}
			if err := srv.Err(); err != nil {
				t.Fatalf("Err() = %v while the route runs", err)
			}
		})
	}
}

// TestStoppedRouteFailsServe: a listener that closes outside Shutdown ends
// the route for good, so Serve returns at once (the process exits non-zero
// and restarts) even while other routes still run, and Err reports it.
func TestStoppedRouteFailsServe(t *testing.T) {
	p := newTestPKI(t)
	a, b := loopbackListener(t), loopbackListener(t)
	srv, served := serveOn(t, Config{Routes: []Route{
		{Role: Server, Listen: a.Addr().String(), Upstream: "127.0.0.1:1", Allow: []string{"caddy"}},
		{Role: Server, Listen: b.Addr().String(), Upstream: "127.0.0.1:1", Allow: []string{"caddy"}},
	}, Source: p.source(t, "litellm"), Mode: pki.Required}, a, b)
	if err := srv.Err(); err != nil {
		t.Fatalf("Err() = %v before anything failed", err)
	}
	_ = a.Close()
	select {
	case err := <-served:
		if err == nil {
			t.Fatal("Serve returned nil after a route stopped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve kept running with a dead route")
	}
	if srv.Err() == nil {
		t.Fatal("Err() is nil after a route stopped")
	}
}

// TestHandshakeLimit: a server route holds at most MaxHandshakes
// connections in the handshake; more are closed at once, and a freed slot
// is reused.
func TestHandshakeLimit(t *testing.T) {
	p := newTestPKI(t)
	upstream := httpUpstream(t)
	ln := loopbackListener(t)
	srv, _ := serveOn(t, Config{Routes: []Route{{Role: Server, Listen: ln.Addr().String(), Upstream: upstream, Allow: []string{"caddy"}}},
		Source: p.source(t, "litellm"), Mode: pki.Required, MaxHandshakes: 2, HandshakeTimeout: 30 * time.Second}, ln)

	// Two silent connections take both slots.
	var held []net.Conn
	for range 2 {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		held = append(held, c)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(srv.handshakes[0]) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d handshakes in flight, want 2", len(srv.handshakes[0]))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A third is closed without waiting for the handshake timeout.
	extra, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	_ = extra.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := extra.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("connection over the limit: read %v, want it closed", err)
	}

	// Freeing a slot lets an authenticated client in again.
	_ = held[0].Close()
	_, front := start(t, p.source(t, "caddy"), pki.Required, Route{Role: Client, Upstream: ln.Addr().String(), Expect: "litellm"})
	deadline = time.Now().Add(5 * time.Second)
	for {
		body, err := httpGet("http://" + front + "/stream")
		if err == nil && body != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a slot freed: %q, %v", body, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
