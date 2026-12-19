package pki

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"time"
)

// Material is what one side of an mTLS connection needs: its own
// certificate chain and key, and the root that peers must chain to.
type Material struct {
	// Cert is the leaf and intermediate with the key; Cert.Leaf is parsed.
	Cert     *tls.Certificate
	Roots    *x509.CertPool
	Identity string
	NotAfter time.Time
}

// Source hands out the current material; implementations swap it on
// rotation, and TLS configurations ask again for every handshake.
type Source interface {
	Material() *Material
}

// NewMaterial parses the PEM files of a leaf: the chain (leaf first), its
// key and the root certificate(s).
func NewMaterial(chainPEM, keyPEM, rootPEM []byte) (*Material, error) {
	cert, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("certificate and key: %w", err)
	}
	if len(cert.Certificate) < 2 {
		return nil, errors.New("certificate file must hold the leaf followed by the intermediate")
	}
	id, err := Identity(cert.Leaf)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(rootPEM) {
		return nil, errors.New("no root certificate in the CA file")
	}
	return &Material{Cert: &cert, Roots: roots, Identity: id, NotAfter: cert.Leaf.NotAfter}, nil
}

// Verify checks that the material is usable at now: its chain verifies to
// its own roots for both server and client authentication, and the leaf
// carries the identity. (NewMaterial already checked that the key matches.)
func (m *Material) Verify(now time.Time) error {
	chain := make([]*x509.Certificate, 0, len(m.Cert.Certificate))
	for _, der := range m.Cert.Certificate {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return err
		}
		chain = append(chain, c)
	}
	for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth} {
		if _, err := VerifyPeer(chain, m.Roots, usage, []string{m.Identity}, now); err != nil {
			return err
		}
	}
	return nil
}

// staticSource always returns the same material.
type staticSource struct{ m *Material }

func (s staticSource) Material() *Material { return s.m }

// StaticSource returns a Source that never rotates (tests, one-shot tools).
func StaticSource(m *Material) Source { return staticSource{m} }
