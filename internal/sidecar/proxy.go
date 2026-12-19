// Package sidecar is a TCP-level mTLS proxy for components that cannot do
// mTLS themselves (Caddy, LiteLLM): it shares their network namespace, so
// they talk plain TCP to localhost. Server routes terminate mTLS in front
// of the component; client routes originate it for the component's calls.
// Bytes pass untouched (no HTTP parsing), so streams and uploads work as
// they are. Certificates come from a pki.Source per handshake, so rotation
// needs no restart and never cuts an open connection.
package sidecar

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/Cl3mi/vramgate/internal/pki"
)

// Config configures a Proxy.
type Config struct {
	Routes []Route
	Source pki.Source
	// Mode applies to server routes: Required or Permissive.
	Mode pki.Mode
	Log  *slog.Logger
	// HandshakeTimeout bounds a TLS handshake, DialTimeout an upstream
	// connect; zero means 10 s each.
	HandshakeTimeout, DialTimeout time.Duration
	// MaxHandshakes caps the connections of one server route that are
	// still in the TLS handshake (unauthenticated); more are closed at
	// once. Zero means 1024.
	MaxHandshakes int
	Now           pki.Clock
}

// Proxy runs the routes of one sidecar.
type Proxy struct {
	cfg Config
	lns []net.Listener
	// handshakes holds a slot per server-route connection in the handshake
	// (nil for client routes).
	handshakes []chan struct{}

	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	closing bool
	err     error          // why a route stopped
	active  sync.WaitGroup // connections being proxied
	accepts sync.WaitGroup // accept loops
}

// New validates cfg.
func New(cfg Config) (*Proxy, error) {
	switch {
	case len(cfg.Routes) == 0:
		return nil, errors.New("sidecar: no --server or --client route")
	case cfg.Source == nil:
		return nil, errors.New("sidecar: no certificate source")
	case cfg.Mode != pki.Required && cfg.Mode != pki.Permissive:
		return nil, fmt.Errorf("sidecar: mTLS mode %q: want required or permissive", cfg.Mode)
	}
	for _, r := range cfg.Routes {
		if r.Role == Client {
			if err := checkLoopback(r.Listen); err != nil {
				return nil, fmt.Errorf("sidecar: %w", err)
			}
		}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = 10 * time.Second
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	if cfg.MaxHandshakes <= 0 {
		cfg.MaxHandshakes = 1024
	}
	p := &Proxy{cfg: cfg, conns: map[net.Conn]struct{}{}}
	for _, r := range cfg.Routes {
		var slots chan struct{}
		if r.Role == Server {
			slots = make(chan struct{}, cfg.MaxHandshakes)
		}
		p.handshakes = append(p.handshakes, slots)
	}
	return p, nil
}

// Listen binds every route; on failure nothing stays bound.
func (p *Proxy) Listen(ctx context.Context) error {
	for _, r := range p.cfg.Routes {
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", r.Listen)
		if err != nil {
			for _, l := range p.lns {
				_ = l.Close()
			}
			p.lns = nil
			return fmt.Errorf("sidecar %s listener: %w", r.Role, err)
		}
		p.lns = append(p.lns, ln)
	}
	return nil
}

// Addr returns the bound address of route i (after Listen).
func (p *Proxy) Addr(i int) net.Addr { return p.lns[i].Addr() }

// Serve accepts connections on every route until Shutdown and returns nil
// then. Accept errors are retried; if a route stops anyway (its listener
// closed outside Shutdown), Serve returns that error at once, while the
// other routes still run, so the caller shuts down and exits non-zero
// instead of serving with a route missing.
func (p *Proxy) Serve() error {
	errc := make(chan error, len(p.lns))
	for i, ln := range p.lns {
		p.accepts.Add(1)
		go func() {
			defer p.accepts.Done()
			errc <- p.acceptLoop(ln, p.cfg.Routes[i], p.handshakes[i])
		}()
	}
	for range p.lns {
		if err := <-errc; err != nil {
			p.mu.Lock()
			p.err = err
			p.mu.Unlock()
			return err
		}
	}
	return nil
}

// Err returns why a route stopped, or nil while every route accepts.
func (p *Proxy) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// maxAcceptBackoff caps the pause after a failed accept.
const maxAcceptBackoff = time.Second

func (p *Proxy) acceptLoop(ln net.Listener, r Route, slots chan struct{}) error {
	var serverTLS, clientTLS *tls.Config
	switch r.Role {
	case Server:
		serverTLS = pki.ServerConfig(p.cfg.Source, p.cfg.Mode, r.Allow, p.cfg.Log, p.cfg.Now)
	case Client:
		clientTLS = pki.ClientConfig(p.cfg.Source, r.Expect, p.cfg.Now)
		if host, _, err := net.SplitHostPort(r.Upstream); err == nil {
			clientTLS.ServerName = host // SNI only; identity is checked by URI
		}
	}
	backoff := 5 * time.Millisecond
	var lastLimitLog time.Time
	for {
		conn, err := ln.Accept()
		if err != nil {
			if p.isClosing() {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return fmt.Errorf("sidecar %s route on %s stopped: %w", r.Role, r.Listen, err)
			}
			// Like net/http, every other error (EMFILE, ENFILE, ECONNABORTED,
			// ...) is taken as transient: back off and keep the route.
			p.cfg.Log.Warn("sidecar_accept_failed", "role", r.Role, "listen", r.Listen, "err", err.Error(), "retry_in", backoff)
			time.Sleep(backoff)
			backoff = min(2*backoff, maxAcceptBackoff)
			continue
		}
		backoff = 5 * time.Millisecond
		if slots != nil {
			select {
			case slots <- struct{}{}:
			default:
				// Too many unauthenticated connections: refuse this one
				// rather than let a flood exhaust descriptors.
				_ = conn.Close()
				if now := time.Now(); now.Sub(lastLimitLog) >= time.Second {
					lastLimitLog = now
					p.cfg.Log.Warn("sidecar_handshake_limit", "listen", r.Listen, "max", p.cfg.MaxHandshakes)
				}
				continue
			}
		}
		if !p.track(conn) {
			_ = conn.Close()
			if slots != nil {
				<-slots
			}
			continue
		}
		go func() {
			defer p.untrack(conn)
			if r.Role == Server {
				p.serveServer(conn, r, serverTLS, func() { <-slots })
			} else {
				p.serveClient(conn, r, clientTLS)
			}
		}()
	}
}

// serveServer terminates mTLS from a peer and forwards to the upstream;
// release frees the connection's handshake slot.
func (p *Proxy) serveServer(raw net.Conn, r Route, cfg *tls.Config, release func()) {
	defer raw.Close()
	tc := tls.Server(raw, cfg)
	err := p.handshake(tc)
	release()
	if err != nil {
		p.cfg.Log.Warn("mtls_handshake_failed", "role", Server, "listen", r.Listen, "remote", raw.RemoteAddr().String(), "err", err.Error())
		return
	}
	up, err := p.dial(r.Upstream)
	if err != nil {
		p.cfg.Log.Warn("sidecar_upstream_unreachable", "role", Server, "upstream", r.Upstream, "err", err.Error())
		return
	}
	if !p.track(up) {
		_ = up.Close()
		return
	}
	defer p.untrackOnly(up)
	pipe(tc, up)
}

// serveClient forwards a local plain connection over mTLS to the upstream.
func (p *Proxy) serveClient(local net.Conn, r Route, cfg *tls.Config) {
	defer local.Close()
	raw, err := p.dial(r.Upstream)
	if err != nil {
		p.cfg.Log.Warn("sidecar_upstream_unreachable", "role", Client, "upstream", r.Upstream, "err", err.Error())
		return
	}
	if !p.track(raw) {
		_ = raw.Close()
		return
	}
	defer p.untrackOnly(raw)
	tc := tls.Client(raw, cfg)
	if err := p.handshake(tc); err != nil {
		_ = raw.Close()
		p.cfg.Log.Warn("mtls_handshake_failed", "role", Client, "upstream", r.Upstream, "err", err.Error())
		return
	}
	pipe(local, tc)
}

func (p *Proxy) handshake(tc *tls.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.cfg.HandshakeTimeout)
	defer cancel()
	return tc.HandshakeContext(ctx)
}

func (p *Proxy) dial(addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), p.cfg.DialTimeout)
	defer cancel()
	return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
}

// track registers a connection; false once shutdown has begun.
func (p *Proxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return false
	}
	p.conns[c] = struct{}{}
	p.active.Add(1)
	return true
}

// untrack closes and forgets c.
func (p *Proxy) untrack(c net.Conn) {
	_ = c.Close()
	p.untrackOnly(c)
}

func (p *Proxy) untrackOnly(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.conns[c]; ok {
		delete(p.conns, c)
		p.active.Done()
	}
}

func (p *Proxy) isClosing() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closing
}

// Shutdown stops accepting and waits for open connections to finish; when
// ctx ends first it closes them and returns ctx's error.
func (p *Proxy) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	p.closing = true
	p.mu.Unlock()
	for _, ln := range p.lns {
		_ = ln.Close()
	}
	p.accepts.Wait()
	done := make(chan struct{})
	go func() { p.active.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	<-done
	return ctx.Err()
}

// closeWriter is a connection that can half-close (TCP and TLS both can).
type closeWriter interface{ CloseWrite() error }

// pipe copies both directions until both are done. A clean EOF on one side
// half-closes the other, so request/response protocols that shut down
// their write side still get the answer; an error tears both down.
func pipe(a, b net.Conn) {
	var wg sync.WaitGroup
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		if _, err := io.Copy(dst, src); err != nil {
			_ = a.Close()
			_ = b.Close()
			return
		}
		if cw, ok := dst.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	wg.Add(2)
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}
