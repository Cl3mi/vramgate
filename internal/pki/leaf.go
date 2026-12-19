package pki

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"time"
)

// Leaf is a freshly issued certificate with its key, in memory and as the
// PEM files a consumer reads.
type Leaf struct {
	Cert *x509.Certificate
	// ChainPEM is the leaf followed by the intermediate.
	ChainPEM []byte
	// KeyPEM is the unencrypted PKCS #8 key.
	KeyPEM []byte
	// RootPEM is the trust anchor for verifying peers.
	RootPEM []byte
}

// Issue creates a leaf for service, valid from now−Backdate until now+ttl
// (never past the intermediate), with a new P-256 key, SAN URI
// spiffe://vramgate/<service>, DNS SAN <service> and both server and client
// authentication.
func (ca *CA) Issue(service string, ttl time.Duration, now time.Time) (*Leaf, error) {
	if err := ValidService(service); err != nil {
		return nil, err
	}
	if ttl <= 0 {
		return nil, errors.New("issue: lifetime must be positive")
	}
	if !now.Before(ca.Intermediate.NotAfter) {
		return nil, fmt.Errorf("issue %s: the intermediate CA expired at %s (run vramgate ca renew-intermediate)", service, ca.Intermediate.NotAfter)
	}
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	notAfter := now.Add(ttl)
	if notAfter.After(ca.Intermediate.NotAfter) {
		notAfter = ca.Intermediate.NotAfter
	}
	cert, err := sign(&x509.Certificate{
		Subject:   pkix.Name{CommonName: service},
		NotBefore: now.Add(-Backdate), NotAfter: notAfter,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:                  []*url.URL{IdentityURI(service)},
		DNSNames:              []string{service},
	}, ca.Intermediate, &key.PublicKey, ca.key)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return &Leaf{
		Cert:     cert,
		ChainPEM: append(certPEM(cert), certPEM(ca.Intermediate)...),
		KeyPEM:   pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
		RootPEM:  certPEM(ca.Root),
	}, nil
}

// RenewalTime is when a leaf is due for renewal: after 2/3 of its lifetime,
// counted from the issue time (NotBefore + Backdate).
func RenewalTime(c *x509.Certificate) time.Time {
	issued := c.NotBefore.Add(Backdate)
	return issued.Add(c.NotAfter.Sub(issued) * 2 / 3)
}
