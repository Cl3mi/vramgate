package sidecar

import (
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/Cl3mi/vramgate/internal/pki"
)

// Role is which side of mTLS a route terminates.
type Role string

const (
	// Server accepts mTLS from allowed identities and forwards plain TCP to
	// a local upstream (in front of the component).
	Server Role = "server"
	// Client accepts plain TCP on loopback and forwards it over mTLS to an
	// upstream with the expected identity (for the component's outbound
	// calls).
	Client Role = "client"
)

// Route is one listener of a sidecar.
type Route struct {
	Role     Role
	Listen   string
	Upstream string
	// Allow are the identities a server route lets in.
	Allow []string
	// Expect is the identity a client route requires of its upstream.
	Expect string
}

// ParseRoute parses a --server or --client value:
// <listen>=<upstream-host>:<port>:<identities>. Identities are a comma list
// for a server route and exactly one name for a client route.
func ParseRoute(role Role, spec string) (Route, error) {
	listen, rest, ok := strings.Cut(spec, "=")
	if !ok {
		return Route{}, fmt.Errorf("--%s %q: want <listen>=<upstream>:<port>:<identity>", role, spec)
	}
	i := strings.LastIndex(rest, ":")
	if i < 0 {
		return Route{}, fmt.Errorf("--%s %q: no identity after the upstream", role, spec)
	}
	r := Route{Role: role, Listen: listen, Upstream: rest[:i]}
	for _, addr := range []string{r.Listen, r.Upstream} {
		if _, port, err := net.SplitHostPort(addr); err != nil || port == "" {
			return Route{}, fmt.Errorf("--%s %q: %q is not host:port", role, spec, addr)
		}
	}
	ids, err := pki.ParseServices(rest[i+1:])
	if err != nil {
		return Route{}, fmt.Errorf("--%s %q: %w", role, spec, err)
	}
	if len(ids) == 0 {
		return Route{}, fmt.Errorf("--%s %q: no identity after the upstream", role, spec)
	}
	switch role {
	case Server:
		r.Allow = ids
	case Client:
		if len(ids) != 1 {
			return Route{}, fmt.Errorf("--client %q: expect exactly one upstream identity", spec)
		}
		r.Expect = ids[0]
	default:
		return Route{}, fmt.Errorf("unknown role %q", role)
	}
	return r, nil
}

// checkLoopback requires a literal loopback address: a client route
// accepts unauthenticated plain TCP and must not be reachable from the
// network.
func checkLoopback(listen string) error {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() {
		return fmt.Errorf("client listener %s must bind a loopback IP (127.0.0.1 or ::1)", listen)
	}
	return nil
}
