package pki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Files of a PKI directory (the one the orchestrator reads) and of a root
// key directory. The certificates are public. The intermediate key is
// encrypted with the CA passphrase; the root key, with a passphrase of its
// own, lives only in the root key directory (root.pem is copied there too),
// which the orchestrator never mounts: a compromised orchestrator holds one
// intermediate, not the root.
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

// InitCA creates a root CA, whose key (encrypted with rootPass) goes to
// rootDir, and an intermediate CA in dir (its key encrypted with pass).
// rootDir and dir must not nest, rootDir must lie outside dataDir (the
// orchestrator's data directory, holding dir; "" skips that check), and the
// two passphrases must differ. It refuses to touch directories that already
// hold any CA file.
func InitCA(dir, rootDir, dataDir string, rootPass, pass []byte, now time.Time) error {
	if err := checkRootDir(dir, rootDir, dataDir); err != nil {
		return err
	}
	if len(rootPass) == 0 || len(pass) == 0 {
		return errors.New("init CA: empty passphrase")
	}
	if bytes.Equal(rootPass, pass) {
		return errors.New("init CA: the root key needs a passphrase of its own, not the CA passphrase the orchestrator holds")
	}
	for _, f := range []string{filepath.Join(dir, RootFile), filepath.Join(dir, RootKeyFile), filepath.Join(dir, IntermediateFile),
		filepath.Join(dir, IntermediateKeyFile), filepath.Join(rootDir, RootFile), filepath.Join(rootDir, RootKeyFile)} {
		if _, err := os.Lstat(f); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s exists; refusing to overwrite a CA", f)
		}
	}
	// The orchestrator reads the pki dir through its group (in Compose the
	// ca tool runs as a uid of its own); the root key directory is the ca
	// tool's alone.
	for d, mode := range map[string]os.FileMode{dir: 0o750, rootDir: 0o700} {
		if err := mkdirMode(d, mode); err != nil {
			return fmt.Errorf("CA dir: %w", err)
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
	encRoot, err := encryptKey(rootKey, roleRoot, rootPass)
	if err != nil {
		return err
	}
	inter, interKey, err := newIntermediate(root, rootKey, now)
	if err != nil {
		return err
	}
	encInter, err := encryptKey(interKey, roleIntermediate, pass)
	if err != nil {
		return err
	}
	// Keys first: a crash leaves no certificate without its key.
	for _, f := range []struct {
		path string
		data []byte
		mode os.FileMode
	}{
		{filepath.Join(rootDir, RootKeyFile), encRoot, 0o600},
		{filepath.Join(dir, IntermediateKeyFile), encInter, 0o640},
		{filepath.Join(rootDir, RootFile), certPEM(root), 0o644},
		{filepath.Join(dir, RootFile), certPEM(root), 0o644},
		{filepath.Join(dir, IntermediateFile), certPEM(inter), 0o644},
	} {
		if err := writeNew(f.path, f.data, f.mode); err != nil {
			return err
		}
	}
	return nil
}

// checkRootDir refuses a root key directory that is dir or lies inside it,
// or holds dir, and, if dataDir is not empty, one that is dataDir or lies
// inside it (also through symbolic links): the orchestrator mounts the
// whole data directory, and whoever reads dir would read the root key. dir
// must then lie inside dataDir.
func checkRootDir(dir, rootDir, dataDir string) error {
	if rootDir == "" {
		return errors.New("no root key directory")
	}
	d, err := resolve(dir)
	if err != nil {
		return err
	}
	r, err := resolve(rootDir)
	if err != nil {
		return err
	}
	switch {
	case within(r, d):
		return fmt.Errorf("root key directory %s is inside the pki directory %s; keep the root key where the orchestrator cannot read it", rootDir, dir)
	case within(d, r):
		return fmt.Errorf("the pki directory %s is inside the root key directory %s; keep them apart", dir, rootDir)
	case dataDir == "":
		return nil
	}
	dd, err := resolve(dataDir)
	if err != nil {
		return err
	}
	if !within(d, dd) {
		return fmt.Errorf("the pki directory %s is not inside the data directory %s", dir, dataDir)
	}
	if within(r, dd) {
		return fmt.Errorf("root key directory %s is inside the data directory %s, which the orchestrator mounts; keep the root key outside it", rootDir, dataDir)
	}
	return nil
}

// within reports whether the clean absolute path p is parent or lies
// inside it.
func within(p, parent string) bool {
	rel, err := filepath.Rel(parent, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolve returns the absolute form of p with the symbolic links in its
// existing part resolved.
func resolve(p string) (string, error) {
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	rest := ""
	for {
		r, err := filepath.EvalSymlinks(p)
		if err == nil {
			return filepath.Join(r, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(p, rest), nil
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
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
		if inter, err = finishRenewal(dir, key); err != nil {
			return nil, err
		}
	}
	if err := inter.CheckSignatureFrom(root); err != nil {
		return nil, fmt.Errorf("%s is not signed by %s: %w", IntermediateFile, RootFile, err)
	}
	return &CA{Root: root, Intermediate: inter, key: key}, nil
}

// pendingSuffix marks the files of an intermediate renewal that has not
// taken effect yet.
const pendingSuffix = ".new"

// renewStep is called after each step of RenewIntermediate; tests make it
// fail to simulate a crash there.
var renewStep = func(string) error { return nil }

// RenewIntermediate replaces the intermediate CA in dir with a new one (same
// root, new key, a fresh year), signed with the root key from rootDir
// (decrypted with rootPass; rootDir and dataDir as for InitCA); pass
// encrypts the new intermediate key. Leaves issued by the old
// intermediate stay valid until they expire: consumers trust the root.
//
// The key and certificate cannot be replaced together, so a crash must
// leave something recoverable. The new pair is first written and synced as
// intermediate.{key,pem}.new (step "prepared"); a crash here leaves the old
// pair in force, and the next renewal refuses to run until the operator
// removes the two files (they may belong to a renewal running now). Then
// the key is renamed into place (step "key"); a crash here leaves only
// intermediate.pem.new, which belongs to the key in place: LoadCA (and so
// the next serve or renewal) renames it into place. Last the certificate.
func RenewIntermediate(dir, rootDir, dataDir string, rootPass, passphrase []byte, now time.Time) error {
	if err := checkRootDir(dir, rootDir, dataDir); err != nil {
		return err
	}
	keyPath, certPath := filepath.Join(dir, IntermediateKeyFile), filepath.Join(dir, IntermediateFile)
	keyNew, certNew := keyPath+pendingSuffix, certPath+pendingSuffix
	if _, err := os.Lstat(keyNew); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s exists: another renewal is running, or one was interrupted before it took effect "+
			"(the current intermediate is unchanged); if none is running, remove %s and %s and run again", keyNew, keyNew, certNew)
	}
	if _, err := os.Lstat(certNew); err == nil {
		// Interrupted after the key: finish that renewal first.
		if _, err := LoadCA(dir, passphrase); err != nil {
			return err
		}
	}
	root, err := readCert(filepath.Join(dir, RootFile))
	if err != nil {
		return err
	}
	rootKey, err := readKey(filepath.Join(rootDir, RootKeyFile), rootPass)
	if err != nil {
		return err
	}
	if !rootKey.PublicKey.Equal(root.PublicKey) {
		return fmt.Errorf("%s does not belong to %s", filepath.Join(rootDir, RootKeyFile), filepath.Join(dir, RootFile))
	}
	inter, key, err := newIntermediate(root, rootKey, now)
	if err != nil {
		return err
	}
	enc, err := encryptKey(key, roleIntermediate, passphrase)
	if err != nil {
		return err
	}
	// O_EXCL: of two concurrent renewals, the second fails here.
	if err := writeNew(keyNew, enc, 0o640); err != nil {
		return err
	}
	if err := writeNew(certNew, certPEM(inter), 0o644); err != nil {
		_ = os.Remove(keyNew)
		_ = os.Remove(certNew)
		return err
	}
	for _, step := range []struct {
		name     string
		from, to string
	}{{"prepared", "", ""}, {"key", keyNew, keyPath}, {"certificate", certNew, certPath}} {
		if step.from != "" {
			if err := os.Rename(step.from, step.to); err != nil {
				return fmt.Errorf("renew intermediate: %w", err)
			}
		}
		if err := syncDir(dir); err != nil {
			return err
		}
		if err := renewStep(step.name); err != nil {
			return err
		}
	}
	return nil
}

// finishRenewal completes a renewal that stopped after putting its key in
// place: intermediate.pem.new must hold key's certificate, and is renamed
// over intermediate.pem (if that fails, the certificate is still returned
// for this process).
func finishRenewal(dir string, key *ecdsa.PrivateKey) (*x509.Certificate, error) {
	certPath := filepath.Join(dir, IntermediateFile)
	pending, err := readCert(certPath + pendingSuffix)
	if err != nil || !key.PublicKey.Equal(pending.PublicKey) {
		return nil, fmt.Errorf("%s does not belong to %s, and no interrupted renewal explains it; "+
			"run vramgate ca renew-intermediate (it needs the root key) to issue a matching pair", IntermediateKeyFile, IntermediateFile)
	}
	if err := os.Rename(certPath+pendingSuffix, certPath); err == nil {
		_ = syncDir(dir)
	}
	return pending, nil
}

// CAStatus describes a PKI directory without decrypting anything.
type CAStatus struct {
	Root, Intermediate *x509.Certificate
	// RootKey is where a root key file was found (the pki dir first, then
	// the root key dir), or "".
	RootKey string
	// RootKeyInPKIDir: the orchestrator can read the root key.
	RootKeyInPKIDir bool
	// ChainErr is why the intermediate does not verify against the root at
	// the inspection time (expired, wrong root, ...), or nil.
	ChainErr error
}

// InspectCA reads the CA certificates in dir and verifies the chain at now;
// it looks for the root key in dir and, if not empty, rootDir.
func InspectCA(dir, rootDir string, now time.Time) (*CAStatus, error) {
	root, err := readCert(filepath.Join(dir, RootFile))
	if err != nil {
		return nil, err
	}
	inter, err := readCert(filepath.Join(dir, IntermediateFile))
	if err != nil {
		return nil, err
	}
	st := &CAStatus{Root: root, Intermediate: inter}
	switch {
	case RootKeyInDir(dir):
		st.RootKey, st.RootKeyInPKIDir = filepath.Join(dir, RootKeyFile), true
	case rootDir != "" && RootKeyInDir(rootDir):
		st.RootKey = filepath.Join(rootDir, RootKeyFile)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	_, st.ChainErr = inter.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	return st, nil
}

// RootKeyInDir reports whether dir holds a root key file.
func RootKeyInDir(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, RootKeyFile))
	return err == nil
}

// Bounds of FindRootKeys: how deep it descends, and the largest file whose
// content it reads (a key file is under 1 KiB).
const (
	rootKeyScanDepth = 4
	rootKeyScanSize  = 1 << 20
)

// FindRootKeys returns the root CA keys in dir (the orchestrator's data
// directory, which it mounts whole): files and symbolic links named
// root.key, and files holding a vramgate key file labelled as a root key
// (so a renamed root key is found too, and an intermediate key under any
// name is not). It descends at most rootKeyScanDepth levels, skips the
// directories in skip (the model store), does not follow symbolic links to
// directories, reads only regular files of at most rootKeyScanSize bytes,
// and passes over what it cannot read.
func FindRootKeys(dir string, skip ...string) []string {
	// Links in the paths themselves are resolved: a data directory named
	// through one is walked all the same.
	evalLinks := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	dir = evalLinks(dir)
	skipped := make([]string, len(skip))
	for i, p := range skip {
		skipped[i] = evalLinks(p)
	}
	// Files are read through root: a link swapped in during the walk
	// cannot lead outside dir.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	var found []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // unreadable: skipped, the walk goes on
		}
		if d.IsDir() {
			if slices.Contains(skipped, path) || (path != dir && strings.Count(path[len(dir):], string(filepath.Separator)) >= rootKeyScanDepth) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == RootKeyFile && (d.Type().IsRegular() || d.Type()&fs.ModeSymlink != 0) {
			found = append(found, path)
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if fi, err := d.Info(); err != nil || fi.Size() > rootKeyScanSize {
			return nil //nolint:nilerr // as above
		}
		if rel, err := filepath.Rel(dir, path); err == nil && holdsRootKey(root, rel) {
			found = append(found, path)
		}
		return nil
	})
	return found
}

// holdsRootKey reports whether the file rel in root holds, within its
// first rootKeyScanSize bytes, a key file labelled as a root key.
func holdsRootKey(root *os.Root, rel string) bool {
	f, err := root.Open(rel)
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, rootKeyScanSize))
	if err != nil {
		return false
	}
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == keyPEMType && block.Headers["Role"] == roleRoot {
			return true
		}
	}
	return false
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
		// Leaves of this CA may only name spiffe://vramgate/... and no IP
		// (RFC 5280 wants the extension critical; Go ties that to this
		// field). DNS names stay unconstrained: single-label service names
		// cannot be expressed as a permitted subtree, and peers are
		// authorized by URI only.
		PermittedURIDomains: []string{TrustDomain}, PermittedDNSDomainsCritical: true,
		ExcludedIPRanges: []*net.IPNet{{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, {IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}},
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

// writeNew creates path with mode (whatever the umask) and the group of its
// directory, as in a setgid directory; it fails if path exists.
func writeNew(path string, data []byte, mode os.FileMode) error {
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if st, ok := dir.Sys().(*syscall.Stat_t); ok {
		if fst, err := f.Stat(); err == nil && fst.Sys().(*syscall.Stat_t).Gid != st.Gid {
			if err := f.Chown(-1, int(st.Gid)); err != nil {
				_ = f.Close()
				return fmt.Errorf("give %s the group of its directory (join that group): %w", path, err)
			}
		}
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

// syncDir makes the renames in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return d.Close()
}
