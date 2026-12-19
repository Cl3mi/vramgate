package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

// Files of a PKI directory. The certificates are public; the keys are
// encrypted with the CA passphrase. The root key is needed only by
// RenewIntermediate and may be moved off the box after InitCA.
const (
	RootFile            = "root.pem"
	RootKeyFile         = "root.key"
	IntermediateFile    = "intermediate.pem"
	IntermediateKeyFile = "intermediate.key"
)

// Lifetimes of the CA certificates.
const (
	RootLifetime         = 10 * 365 * 24 * time.Hour
	IntermediateLifetime = 365 * 24 * time.Hour
)

// CA is a loaded intermediate CA that issues leaf certificates.
type CA struct {
	Root         *x509.Certificate
	Intermediate *x509.Certificate
	key          *ecdsa.PrivateKey
}

// InitCA creates a root and an intermediate CA in dir. It refuses to touch a
// directory that already holds any CA file.
func InitCA(dir string, passphrase []byte, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("pki dir: %w", err)
	}
	for _, f := range []string{RootFile, RootKeyFile, IntermediateFile, IntermediateKeyFile} {
		if _, err := os.Lstat(filepath.Join(dir, f)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("pki dir %s already holds %s; refusing to overwrite a CA", dir, f)
		}
	}
	rootKey, err := newKey()
	if err != nil {
		return err
	}
	root, err := sign(&x509.Certificate{
		Subject:   pkix.Name{CommonName: "vramgate root CA"},
		NotBefore: now.Add(-Backdate), NotAfter: now.Add(RootLifetime),
		IsCA: true, BasicConstraintsValid: true, MaxPathLen: 1,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}, nil, &rootKey.PublicKey, rootKey)
	if err != nil {
		return err
	}
	encRoot, err := encryptKey(rootKey, passphrase)
	if err != nil {
		return err
	}
	inter, interKey, err := newIntermediate(root, rootKey, now)
	if err != nil {
		return err
	}
	encInter, err := encryptKey(interKey, passphrase)
	if err != nil {
		return err
	}
	// Keys first: a crash leaves no certificate without its key.
	for _, f := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{RootKeyFile, encRoot, 0o600},
		{IntermediateKeyFile, encInter, 0o600},
		{RootFile, certPEM(root), 0o644},
		{IntermediateFile, certPEM(inter), 0o644},
	} {
		if err := writeNew(filepath.Join(dir, f.name), f.data, f.mode); err != nil {
			return err
		}
	}
	return nil
}

// LoadCA reads the root certificate and the intermediate certificate and key
// from dir, and checks that they belong together.
func LoadCA(dir string, passphrase []byte) (*CA, error) {
	root, err := readCert(filepath.Join(dir, RootFile))
	if err != nil {
		return nil, err
	}
	inter, err := readCert(filepath.Join(dir, IntermediateFile))
	if err != nil {
		return nil, err
	}
	key, err := readKey(filepath.Join(dir, IntermediateKeyFile), passphrase)
	if err != nil {
		return nil, err
	}
	if !key.PublicKey.Equal(inter.PublicKey) {
		return nil, fmt.Errorf("%s does not belong to %s", IntermediateKeyFile, IntermediateFile)
	}
	if err := inter.CheckSignatureFrom(root); err != nil {
		return nil, fmt.Errorf("%s is not signed by %s: %w", IntermediateFile, RootFile, err)
	}
	return &CA{Root: root, Intermediate: inter, key: key}, nil
}

// RenewIntermediate replaces the intermediate CA with a new one (same root,
// new key, a fresh year). It needs the root key. Leaves issued by the old
// intermediate stay valid until they expire: consumers trust the root.
func RenewIntermediate(dir string, passphrase []byte, now time.Time) error {
	root, err := readCert(filepath.Join(dir, RootFile))
	if err != nil {
		return err
	}
	rootKey, err := readKey(filepath.Join(dir, RootKeyFile), passphrase)
	if err != nil {
		return err
	}
	if !rootKey.PublicKey.Equal(root.PublicKey) {
		return fmt.Errorf("%s does not belong to %s", RootKeyFile, RootFile)
	}
	inter, key, err := newIntermediate(root, rootKey, now)
	if err != nil {
		return err
	}
	enc, err := encryptKey(key, passphrase)
	if err != nil {
		return err
	}
	if err := writeReplace(filepath.Join(dir, IntermediateKeyFile), enc, 0o600); err != nil {
		return err
	}
	return writeReplace(filepath.Join(dir, IntermediateFile), certPEM(inter), 0o644)
}

// CAStatus describes a PKI directory without decrypting anything.
type CAStatus struct {
	Root, Intermediate *x509.Certificate
	RootKeyPresent     bool
	// ChainErr is why the intermediate does not verify against the root at
	// the inspection time (expired, wrong root, ...), or nil.
	ChainErr error
}

// InspectCA reads the CA certificates in dir and verifies the chain at now.
func InspectCA(dir string, now time.Time) (*CAStatus, error) {
	root, err := readCert(filepath.Join(dir, RootFile))
	if err != nil {
		return nil, err
	}
	inter, err := readCert(filepath.Join(dir, IntermediateFile))
	if err != nil {
		return nil, err
	}
	st := &CAStatus{Root: root, Intermediate: inter}
	if _, err := os.Stat(filepath.Join(dir, RootKeyFile)); err == nil {
		st.RootKeyPresent = true
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	_, st.ChainErr = inter.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	return st, nil
}

// roots returns a pool holding only the root.
func (ca *CA) roots() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(ca.Root)
	return pool
}

func newIntermediate(root *x509.Certificate, rootKey *ecdsa.PrivateKey, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := newKey()
	if err != nil {
		return nil, nil, err
	}
	notAfter := now.Add(IntermediateLifetime)
	if notAfter.After(root.NotAfter) {
		notAfter = root.NotAfter
	}
	cert, err := sign(&x509.Certificate{
		Subject:   pkix.Name{CommonName: "vramgate intermediate CA"},
		NotBefore: now.Add(-Backdate), NotAfter: notAfter,
		IsCA: true, BasicConstraintsValid: true, MaxPathLen: 0, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		// Leaves of this CA may only name spiffe://vramgate/... (RFC 5280
		// wants the extension critical; Go ties that to this field).
		PermittedURIDomains: []string{TrustDomain}, PermittedDNSDomainsCritical: true,
	}, root, &key.PublicKey, rootKey)
	if err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

func newKey() (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}
	return key, nil
}

// sign creates tmpl with a random serial number, signed by parent (nil:
// self-signed) with key.
func sign(tmpl, parent *x509.Certificate, pub *ecdsa.PublicKey, key *ecdsa.PrivateKey) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	tmpl.SerialNumber = serial.Add(serial, big.NewInt(1))
	if parent == nil {
		parent = tmpl
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, key)
	if err != nil {
		return nil, fmt.Errorf("sign %s: %w", tmpl.Subject.CommonName, err)
	}
	return x509.ParseCertificate(der)
}

func certPEM(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

func readCert(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read certificate: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s: no PEM certificate", path)
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func readKey(path string, passphrase []byte) (*ecdsa.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read key: %w", err)
	}
	key, err := decryptKey(data, passphrase)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return key, nil
}

// writeNew creates path with mode; it fails if path exists.
func writeNew(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	return f.Close()
}

// writeReplace atomically replaces path with data via a temporary file in
// the same directory.
func writeReplace(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	if err := writeNew(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
