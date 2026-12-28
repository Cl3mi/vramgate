package pki

import (
	"context"
	"crypto/tls"
	"net"
	"sync/atomic"
)

// IdentityListener wraps the TCP listener under a ServerConfig listener so
// that each connection keeps the identity its handshake verified; an HTTP
// server with ConnContext hands it to its handlers (PeerIdentity). The
// identity is decided once, in the handshake: like the TLS layer, a
// request is not re-authenticated when the peer's certificate expires
// later on a long-lived connection.
func IdentityListener(ln net.Listener) net.Listener { return identityListener{ln} }

type identityListener struct{ net.Listener }

func (l identityListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &identityConn{Conn: c}, nil
}

// identityConn is an accepted connection and the identity verified on it.
type identityConn struct {
	net.Conn
	id atomic.Pointer[string]
}

// verified records the identity ServerConfig verified on c, if c came from
// an IdentityListener.
func verified(c net.Conn, id string) {
	if ic, ok := c.(*identityConn); ok {
		ic.id.Store(&id)
	}
}

type connKey struct{}

// ConnContext is an http.Server ConnContext that makes the connection's
// identity available to PeerIdentity.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	if ic, ok := c.(*identityConn); ok {
		return context.WithValue(ctx, connKey{}, ic)
	}
	return ctx
}

// PeerIdentity returns the identity the TLS handshake of a request's
// connection verified (chain, usage and the allow-list), or "" if none
// was: in permissive mode for a client without a valid certificate, or
// when the server is not set up with IdentityListener and ConnContext.
func PeerIdentity(ctx context.Context) string {
	ic, ok := ctx.Value(connKey{}).(*identityConn)
	if !ok {
		return ""
	}
	if id := ic.id.Load(); id != nil {
		return *id
	}
	return ""
}
