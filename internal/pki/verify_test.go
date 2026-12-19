package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"testing"
	"time"
)

// handLeaf signs a leaf from tmpl with parent's key (the CA's intermediate
// when parent is nil), filling in what every test leaf shares.
func handLeaf(t *testing.T, ca *CA, tmpl *x509.Certificate, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if parent == nil {
		parent, parentKey = ca.Intermediate, ca.key
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl.SerialNumber = serial.Add(serial, big.NewInt(1))
	tmpl.Subject = pkix.Name{CommonName: "test"}
	if tmpl.NotBefore.IsZero() {
		tmpl.NotBefore, tmpl.NotAfter = t0.Add(-Backdate), t0.Add(time.Hour)
	}
	tmpl.BasicConstraintsValid = true
	if tmpl.KeyUsage == 0 {
		tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c, key
}

func spiffe(host, path string) *url.URL { return &url.URL{Scheme: "spiffe", Host: host, Path: path} }

// TestVerifyPeer pins each property VerifyPeer enforces: chain to our root
// at the time, the extended key usage of the role, exactly one URI SAN, the
// trust domain, the URI form and the allow-list.
func TestVerifyPeer(t *testing.T) {
	ca, _ := newTestCA(t)
	foreign, _ := newTestCA(t)
	at := t0.Add(time.Minute)
	both := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	leaf := func(uris []*url.URL, eku []x509.ExtKeyUsage) *x509.Certificate {
		c, _ := handLeaf(t, ca, &x509.Certificate{URIs: uris, ExtKeyUsage: eku}, nil, nil)
		return c
	}
	good := leaf([]*url.URL{spiffe(TrustDomain, "/litellm")}, both)
	// A valid leaf that may sign (no BasicConstraints CA) signs another.
	signer, signerKey := handLeaf(t, ca, &x509.Certificate{
		URIs: []*url.URL{spiffe(TrustDomain, "/vramgate")}, ExtKeyUsage: both,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}, nil, nil)
	signedByLeaf, _ := handLeaf(t, ca, &x509.Certificate{URIs: []*url.URL{spiffe(TrustDomain, "/litellm")}, ExtKeyUsage: both}, signer, signerKey)
	foreignLeaf, _ := handLeaf(t, foreign, &x509.Certificate{URIs: []*url.URL{spiffe(TrustDomain, "/litellm")}, ExtKeyUsage: both}, nil, nil)

	// Only the intermediate key holder could mint one; the name constraint
	// excludes every IP all the same.
	ipLeaf, _ := handLeaf(t, ca, &x509.Certificate{URIs: []*url.URL{spiffe(TrustDomain, "/litellm")}, ExtKeyUsage: both,
		IPAddresses: []net.IP{net.IPv4(10, 0, 0, 1)}}, nil, nil)

	server, client := x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth
	for _, tc := range []struct {
		name  string
		chain []*x509.Certificate
		usage x509.ExtKeyUsage
		at    time.Time
		ok    bool
	}{
		{"valid as server", []*x509.Certificate{good, ca.Intermediate}, server, at, true},
		{"valid as client", []*x509.Certificate{good, ca.Intermediate}, client, at, true},
		{"client-only EKU as server", []*x509.Certificate{leaf([]*url.URL{spiffe(TrustDomain, "/litellm")}, []x509.ExtKeyUsage{client}), ca.Intermediate}, server, at, false},
		{"server-only EKU as client", []*x509.Certificate{leaf([]*url.URL{spiffe(TrustDomain, "/litellm")}, []x509.ExtKeyUsage{server}), ca.Intermediate}, client, at, false},
		{"code-signing EKU", []*x509.Certificate{leaf([]*url.URL{spiffe(TrustDomain, "/litellm")}, []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}), ca.Intermediate}, client, at, false},
		{"two URI SANs", []*x509.Certificate{leaf([]*url.URL{spiffe(TrustDomain, "/litellm"), spiffe(TrustDomain, "/vramgate")}, both), ca.Intermediate}, client, at, false},
		{"no URI SAN", []*x509.Certificate{leaf(nil, both), ca.Intermediate}, client, at, false},
		{"subdomain of the trust domain", []*x509.Certificate{leaf([]*url.URL{spiffe("x."+TrustDomain, "/litellm")}, both), ca.Intermediate}, client, at, false},
		{"port", []*x509.Certificate{leaf([]*url.URL{spiffe(TrustDomain+":1", "/litellm")}, both), ca.Intermediate}, client, at, false},
		{"userinfo", []*x509.Certificate{leaf([]*url.URL{{Scheme: "spiffe", User: url.User("u"), Host: TrustDomain, Path: "/litellm"}}, both), ca.Intermediate}, client, at, false},
		{"query", []*x509.Certificate{leaf([]*url.URL{{Scheme: "spiffe", Host: TrustDomain, Path: "/litellm", RawQuery: "a=b"}}, both), ca.Intermediate}, client, at, false},
		{"IP SAN", []*x509.Certificate{ipLeaf, ca.Intermediate}, client, at, false},
		{"https scheme", []*x509.Certificate{leaf([]*url.URL{{Scheme: "https", Host: TrustDomain, Path: "/litellm"}}, both), ca.Intermediate}, client, at, false},
		{"nested path", []*x509.Certificate{leaf([]*url.URL{spiffe(TrustDomain, "/ns/litellm")}, both), ca.Intermediate}, client, at, false},
		{"identity not allowed", []*x509.Certificate{leaf([]*url.URL{spiffe(TrustDomain, "/caddy")}, both), ca.Intermediate}, client, at, false},
		{"leaf signed by a leaf", []*x509.Certificate{signedByLeaf, signer, ca.Intermediate}, client, at, false},
		{"other CA", []*x509.Certificate{foreignLeaf, foreign.Intermediate}, client, at, false},
		{"other CA's intermediate offered with ours", []*x509.Certificate{foreignLeaf, foreign.Intermediate, ca.Intermediate}, client, at, false},
		{"leaf without its intermediate", []*x509.Certificate{good}, client, at, false},
		{"expired", []*x509.Certificate{good, ca.Intermediate}, client, t0.Add(2 * time.Hour), false},
		{"not yet valid", []*x509.Certificate{good, ca.Intermediate}, client, t0.Add(-time.Hour), false},
		{"empty chain", nil, client, at, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := VerifyPeer(tc.chain, ca.roots(), tc.usage, []string{"litellm", "vramgate"}, tc.at)
			if tc.ok {
				if err != nil || id != "litellm" {
					t.Fatalf("VerifyPeer = %q, %v; want litellm", id, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("VerifyPeer accepted it as %q", id)
			}
		})
	}
	if _, err := VerifyPeer(nil, ca.roots(), client, []string{"litellm"}, at); !errors.Is(err, ErrNoPeerCertificate) {
		t.Errorf("empty chain: %v, want ErrNoPeerCertificate", err)
	}
}

// handMaterial is the material of a hand-signed leaf of ca.
func handMaterial(t *testing.T, ca *CA, c *x509.Certificate, key *ecdsa.PrivateKey) *Material {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMaterial(append(certPEM(c), certPEM(ca.Intermediate)...),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), certPEM(ca.Root))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestTLSConfigsCheckTheRoleEKU: a server must hold serverAuth and a client
// clientAuth, so the two configurations ask VerifyPeer for different usages.
func TestTLSConfigsCheckTheRoleEKU(t *testing.T) {
	ca, _ := newTestCA(t)
	now := Clock(func() time.Time { return t0.Add(time.Minute) })
	only := func(service string, eku x509.ExtKeyUsage) Source {
		c, key := handLeaf(t, ca, &x509.Certificate{URIs: []*url.URL{IdentityURI(service)}, ExtKeyUsage: []x509.ExtKeyUsage{eku}}, nil, nil)
		return StaticSource(handMaterial(t, ca, c, key))
	}
	full := StaticSource(material(t, ca, "litellm"))
	fullServer := StaticSource(material(t, ca, "vramgate"))
	for _, tc := range []struct {
		name           string
		server, client Source
		ok             bool
	}{
		{"both usages on both sides", fullServer, full, true},
		{"server holds clientAuth only", only("vramgate", x509.ExtKeyUsageClientAuth), full, false},
		{"client holds serverAuth only", fullServer, only("litellm", x509.ExtKeyUsageServerAuth), false},
		{"each holds its role's usage only", only("vramgate", x509.ExtKeyUsageServerAuth), only("litellm", x509.ExtKeyUsageClientAuth), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serr, cerr := handshake(t, ServerConfig(tc.server, Required, []string{"litellm"}, discard, now), ClientConfig(tc.client, "vramgate", now))
			if (serr == nil && cerr == nil) != tc.ok {
				t.Fatalf("server err %v, client err %v; want ok %v", serr, cerr, tc.ok)
			}
		})
	}
}
