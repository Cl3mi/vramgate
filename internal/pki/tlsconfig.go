package pki

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
)

// Mode is how a server-side listener treats clients without a valid
// certificate.
type Mode string

const (
	// Off serves plain TCP (the orchestrator's development mode only).
	Off Mode = "off"
	// Permissive accepts such clients, logging a warning per connection: an
	// operator escape hatch that also degrades health.
	Permissive Mode = "permissive"
	// Required rejects them.
	Required Mode = "required"
)

// ParseMode parses a --mtls value; off only where allowOff.
func ParseMode(s string, allowOff bool) (Mode, error) {
	switch m := Mode(s); m {
	case Required, Permissive:
		return m, nil
	case Off:
		if allowOff {
			return m, nil
		}
	}
	if allowOff {
		return "", fmt.Errorf("mTLS mode %q: want off, permissive or required", s)
	}
	return "", fmt.Errorf("mTLS mode %q: want permissive or required", s)
}

var errNoMaterial = errors.New("no certificate loaded")

// ServerConfig returns the TLS configuration of a listener that accepts the
// identities in allowed. Certificates and roots come from src at every
// handshake. In Permissive mode a client without a valid certificate gets
// in, and each such connection logs mtls_permissive_unauthenticated with
// its remote address.
//
// Both configurations check peers in VerifyConnection, not in
// VerifyPeerCertificate as the plan had it (a deliberate deviation, design
// §6.2): Go calls VerifyConnection on TLS 1.3 session resumption too, so a
// resumed session is checked again against the current time and
// allow-list.
//
// A rejected client gets the same TLS alert whatever the reason (an
// expired certificate, one from an unknown CA, the wrong usage or
// identity): crypto/tls answers every VerifyConnection error with
// bad_certificate, and a client without a certificate gets
// certificate_required. The reason is in the server's log only: the
// sidecar's mtls_handshake_failed, and the orchestrator's "TLS handshake
// error" line of net/http.
//
// Under an IdentityListener, each connection keeps the identity verified
// in its handshake, for PeerIdentity; in Permissive mode a connection
// without a valid certificate keeps none.
func ServerConfig(src Source, mode Mode, allowed []string, log *slog.Logger, now Clock) *tls.Config {
	clientAuth := tls.RequireAnyClientCert
	if mode == Permissive {
		clientAuth = tls.RequestClientCert
	}
	getCert := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		if m := src.Material(); m != nil {
			return m.Cert, nil
		}
		return nil, errNoMaterial
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		// A config per connection, so the verifier knows the remote address.
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			remote := hello.Conn.RemoteAddr().String()
			return &tls.Config{
				MinVersion:     tls.VersionTLS13,
				GetCertificate: getCert,
				// The standard verifier is off (ClientAuth does not verify);
				// VerifyConnection checks chain, usage and identity.
				ClientAuth: clientAuth,
				VerifyConnection: func(cs tls.ConnectionState) error {
					m := src.Material()
					if m == nil {
						return errNoMaterial
					}
					id, err := VerifyPeer(cs.PeerCertificates, m.Roots, x509.ExtKeyUsageClientAuth, allowed, now.now())
					if err != nil && mode == Permissive {
						log.Warn("mtls_permissive_unauthenticated", "remote", remote, "err", err.Error())
						return nil
					}
					if err == nil {
						verified(hello.Conn, id)
					}
					return err
				},
			}, nil
		},
	}
}

// ClientConfig returns the TLS configuration of a client that presents
// src's certificate and accepts only a server whose identity is expected.
//
// Standard verification is skipped because it checks DNS names; the SPIFFE
// pattern verifies the chain against our root and the URI identity instead,
// which VerifyConnection does in full on every handshake.
func ClientConfig(src Source, expected string, now Clock) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, //nolint:gosec // G402: replaced by VerifyConnection (chain to our root + identity)
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			if m := src.Material(); m != nil {
				return m.Cert, nil
			}
			return nil, errNoMaterial
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			m := src.Material()
			if m == nil {
				return errNoMaterial
			}
			_, err := VerifyPeer(cs.PeerCertificates, m.Roots, x509.ExtKeyUsageServerAuth, []string{expected}, now.now())
			return err
		},
	}
}
