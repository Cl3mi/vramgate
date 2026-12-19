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

// staticSource always returns the same material.
type staticSource struct{ m *Material }

func (s staticSource) Material() *Material { return s.m }

// StaticSource returns a Source that never rotates (tests, one-shot tools).
func StaticSource(m *Material) Source { return staticSource{m} }
