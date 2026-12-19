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
	Now                           pki.Clock
}

// Proxy runs the routes of one sidecar.
type Proxy struct {
	cfg Config
	lns []net.Listener

	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	closing bool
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
	return &Proxy{cfg: cfg, conns: map[net.Conn]struct{}{}}, nil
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

// Serve accepts connections on every route until Shutdown; it returns nil
// then, or the first accept error that is not the shutdown.
func (p *Proxy) Serve() error {
	errc := make(chan error, len(p.lns))
	for i, ln := range p.lns {
		p.accepts.Add(1)
		go func() {
			defer p.accepts.Done()
			errc <- p.acceptLoop(ln, p.cfg.Routes[i])
		}()
	}
	p.accepts.Wait()
	close(errc)
	var first error
	for err := range errc {
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (p *Proxy) acceptLoop(ln net.Listener, r Route) error {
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
	for {
		conn, err := ln.Accept()
		if err != nil {
			if p.isClosing() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(backoff)
				backoff = min(2*backoff, time.Second)
				continue
			}
			return fmt.Errorf("sidecar accept on %s: %w", r.Listen, err)
		}
		backoff = 5 * time.Millisecond
		if !p.track(conn) {
			_ = conn.Close()
			continue
		}
		go func() {
			defer p.untrack(conn)
			if r.Role == Server {
				p.serveServer(conn, r, serverTLS)
			} else {
				p.serveClient(conn, r, clientTLS)
			}
		}()
	}
}

// serveServer terminates mTLS from a peer and forwards to the upstream.
func (p *Proxy) serveServer(raw net.Conn, r Route, cfg *tls.Config) {
	defer raw.Close()
	tc := tls.Server(raw, cfg)
	if err := p.handshake(tc); err != nil {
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
