package pki

import (
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ErrNoPeerCertificate means the peer sent no certificate.
var ErrNoPeerCertificate = errors.New("peer sent no certificate")

// VerifyPeer checks a peer's chain as received in the handshake (leaf
// first, then the intermediate): it must verify against roots at now for
// usage, and the leaf's identity must be one of allowed. It returns the
// identity. Hostnames are not checked: the SPIFFE identity is the name.
func VerifyPeer(chain []*x509.Certificate, roots *x509.CertPool, usage x509.ExtKeyUsage, allowed []string, now time.Time) (string, error) {
	if len(chain) == 0 {
		return "", ErrNoPeerCertificate
	}
	inter := x509.NewCertPool()
	for _, c := range chain[1:] {
		inter.AddCert(c)
	}
	leaf := chain[0]
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: inter, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{usage},
	}); err != nil {
		return "", fmt.Errorf("peer certificate: %w", err)
	}
	id, err := Identity(leaf)
	if err != nil {
		return "", err
	}
	if !slices.Contains(allowed, id) {
		return "", fmt.Errorf("%w: peer %q is not allowed here (allowed: %v)", ErrIdentity, id, allowed)
	}
	return id, nil
}
