package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

var (
	testPass = []byte("test passphrase")
	rootPass = []byte("root passphrase")
	t0       = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
)

// newTestCA initialises a CA in a temporary directory, with the root key in
// rootOf(dir), and loads it.
func newTestCA(t *testing.T) (*CA, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pki")
	if err := InitCA(dir, rootOf(dir), "", rootPass, testPass, t0); err != nil {
		t.Fatal(err)
	}
	ca, err := LoadCA(dir, testPass)
	if err != nil {
		t.Fatal(err)
	}
	return ca, dir
}

// rootOf is the root key directory of a test CA in dir.
func rootOf(dir string) string { return filepath.Join(filepath.Dir(dir), "root") }

func TestInitCA(t *testing.T) {
	ca, dir := newTestCA(t)
	for path, mode := range map[string]os.FileMode{
		filepath.Join(dir, RootFile): 0o644, filepath.Join(dir, IntermediateFile): 0o644, filepath.Join(dir, IntermediateKeyFile): 0o640,
		filepath.Join(rootOf(dir), RootFile): 0o644, filepath.Join(rootOf(dir), RootKeyFile): 0o600,
	} {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, mode %v; want %v", path, err, fi.Mode().Perm(), mode)
		}
	}
	// The root key never enters the directory the orchestrator reads.
	if _, err := os.Lstat(filepath.Join(dir, RootKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s in the pki dir: %v", RootKeyFile, err)
	}
	for d, mode := range map[string]os.FileMode{dir: 0o750, rootOf(dir): 0o700} {
		if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, mode %v; want %v", d, err, fi.Mode().Perm(), mode)
		}
	}
	if a, b := readFile(t, filepath.Join(dir, RootFile)), readFile(t, filepath.Join(rootOf(dir), RootFile)); string(a) != string(b) {
		t.Error("the root certificates in the two directories differ")
	}
	r, in := ca.Root, ca.Intermediate
	if !r.IsCA || r.MaxPathLen != 1 || r.NotAfter.Sub(t0) < 10*365*24*time.Hour-time.Hour {
		t.Errorf("root: IsCA %v MaxPathLen %d NotAfter %v", r.IsCA, r.MaxPathLen, r.NotAfter)
	}
	if !in.IsCA || in.MaxPathLen != 0 || !in.MaxPathLenZero || in.NotAfter.Sub(t0) != IntermediateLifetime {
		t.Errorf("intermediate: IsCA %v MaxPathLen %d/%v NotAfter %v", in.IsCA, in.MaxPathLen, in.MaxPathLenZero, in.NotAfter)
	}
	if !slices.Equal(in.PermittedURIDomains, []string{TrustDomain}) || !in.PermittedDNSDomainsCritical {
		t.Errorf("intermediate name constraints: URI %v critical %v", in.PermittedURIDomains, in.PermittedDNSDomainsCritical)
	}
	if _, ok := in.PublicKey.(*ecdsa.PublicKey); !ok {
		t.Errorf("intermediate key %T, want ECDSA", in.PublicKey)
	}
	if err := InitCA(dir, rootOf(dir), "", rootPass, testPass, t0); err == nil {
		t.Fatal("second init overwrote the CA")
	}
	if _, err := LoadCA(dir, []byte("wrong")); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("wrong passphrase: %v, want ErrPassphrase", err)
	}
	// The root key is encrypted with the root passphrase only.
	if _, err := readKey(filepath.Join(rootOf(dir), RootKeyFile), testPass); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("root key with the intermediate passphrase: %v, want ErrPassphrase", err)
	}
	if _, err := readKey(filepath.Join(rootOf(dir), RootKeyFile), rootPass); err != nil {
		t.Fatalf("root key: %v", err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestInitCARefusesPartialDirectory(t *testing.T) {
	for _, existing := range []struct{ dir, file string }{{"pki", IntermediateKeyFile}, {"pki", RootKeyFile}, {"root", RootKeyFile}, {"root", RootFile}} {
		t.Run(existing.dir+"/"+existing.file, func(t *testing.T) {
			base := t.TempDir()
			dir, root := filepath.Join(base, "pki"), filepath.Join(base, "root")
			for _, d := range []string{dir, root} {
				if err := os.Mkdir(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(base, existing.dir, existing.file), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := InitCA(dir, root, "", rootPass, testPass, t0); err == nil {
				t.Fatalf("init over an existing %s/%s succeeded", existing.dir, existing.file)
			}
			for _, f := range []string{filepath.Join(dir, RootFile), filepath.Join(dir, IntermediateFile), filepath.Join(root, RootKeyFile)} {
				if f == filepath.Join(base, existing.dir, existing.file) {
					continue
				}
				if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refused init left %s behind: %v", f, err)
				}
			}
		})
	}
}

// TestInitCASeparatesRootCustody: the root key directory must lie outside
// the pki directory, which the orchestrator mounts, and the root key needs
// a passphrase of its own.
func TestInitCASeparatesRootCustody(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "pki")
	for _, root := range []string{dir, filepath.Join(dir, "root"), filepath.Join(dir, "a", "..", "root"), dir + "/."} {
		if err := InitCA(dir, root, "", rootPass, testPass, t0); err == nil || !strings.Contains(err.Error(), "inside") {
			t.Errorf("root dir %s: %v, want a refusal", root, err)
		}
	}
	// Through a symbolic link as well.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := InitCA(dir, filepath.Join(link, "root"), "", rootPass, testPass, t0); err == nil || !strings.Contains(err.Error(), "inside") {
		t.Errorf("root dir through a link into the pki dir: %v, want a refusal", err)
	}
	// The other way round: whoever is given the root key directory holds
	// the pki directory too.
	if err := InitCA(filepath.Join(base, "ca", "pki"), filepath.Join(base, "ca"), "", rootPass, testPass, t0); err == nil || !strings.Contains(err.Error(), "inside") {
		t.Errorf("pki dir inside the root dir: %v, want a refusal", err)
	}
	// Anywhere in the data directory (which the orchestrator mounts whole),
	// also through a link, and the data directory itself.
	data := filepath.Join(base, "data")
	dataLink := filepath.Join(base, "data-link")
	if err := os.MkdirAll(filepath.Join(data, "pki"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(data, dataLink); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{data, filepath.Join(data, "ca-root"), filepath.Join(data, "a", "b"), filepath.Join(dataLink, "ca-root"), data + "/../data/x"} {
		if err := InitCA(filepath.Join(data, "pki"), root, data, rootPass, testPass, t0); err == nil || !strings.Contains(err.Error(), "inside") {
			t.Errorf("root dir %s in the data dir: %v, want a refusal", root, err)
		}
	}
	// The pki dir must lie in the data dir it is checked against.
	if err := InitCA(filepath.Join(base, "other", "pki"), filepath.Join(base, "x"), data, rootPass, testPass, t0); err == nil || !strings.Contains(err.Error(), "data directory") {
		t.Errorf("pki dir outside --data-dir: %v, want a refusal", err)
	}
	if err := RenewIntermediate(filepath.Join(data, "pki"), filepath.Join(data, "ca-root"), data, rootPass, testPass, t0); err == nil || !strings.Contains(err.Error(), "data directory") {
		t.Errorf("renewal with the root dir in the data dir: %v, want a refusal", err)
	}
	if entries, err := os.ReadDir(data); err != nil || len(entries) != 1 {
		t.Fatalf("refused inits wrote %v into the data dir (%v)", entries, err)
	}
	if err := InitCA(dir, filepath.Join(base, "root"), "", testPass, testPass, t0); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Errorf("one passphrase for both keys: %v, want a refusal", err)
	}
	if err := InitCA(dir, filepath.Join(base, "root"), "", nil, testPass, t0); err == nil {
		t.Error("empty root passphrase accepted")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > 0 {
		t.Fatalf("refused inits wrote %v (%v)", entries, err)
	}
	// A root dir beside the data dir is fine, the data dir named through a
	// link included.
	if err := InitCA(filepath.Join(data, "pki"), filepath.Join(base, "ca-root"), dataLink, rootPass, testPass, t0); err != nil {
		t.Fatalf("root dir outside the data dir: %v", err)
	}
	if err := RenewIntermediate(filepath.Join(data, "pki"), filepath.Join(base, "ca-root"), data, rootPass, testPass, t0); err != nil {
		t.Fatalf("renewal with the root dir outside the data dir: %v", err)
	}
}

func TestIssueLeaf(t *testing.T) {
	ca, _ := newTestCA(t)
	now := t0.Add(time.Hour)
	l, err := ca.Issue("litellm", 168*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	c := l.Cert
	if !c.NotBefore.Equal(now.Add(-Backdate)) || !c.NotAfter.Equal(now.Add(168*time.Hour)) {
		t.Errorf("validity %v .. %v", c.NotBefore, c.NotAfter)
	}
	if got, want := RenewalTime(c), now.Add(112*time.Hour); !got.Equal(want) {
		t.Errorf("RenewalTime = %v, want %v (2/3 of the lifetime)", got, want)
	}
	if id, err := Identity(c); err != nil || id != "litellm" {
		t.Errorf("Identity = %q, %v", id, err)
	}
	if !slices.Equal(c.DNSNames, []string{"litellm"}) || c.IsCA {
		t.Errorf("DNS SANs %v, IsCA %v", c.DNSNames, c.IsCA)
	}
	if !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		t.Errorf("ExtKeyUsage %v, want server and client", c.ExtKeyUsage)
	}
	m, err := NewMaterial(l.ChainPEM, l.KeyPEM, l.RootPEM)
	if err != nil {
		t.Fatalf("issued files do not load: %v", err)
	}
	if len(m.Cert.Certificate) != 2 {
		t.Fatalf("chain has %d certificates, want leaf and intermediate", len(m.Cert.Certificate))
	}
	if _, err := VerifyPeer(chainOf(t, m), m.Roots, x509.ExtKeyUsageServerAuth, []string{"litellm"}, now); err != nil {
		t.Fatalf("issued leaf does not verify: %v", err)
	}
	if _, err := ca.Issue("Bad_Name", time.Hour, now); err == nil {
		t.Error("invalid service name issued")
	}
	if _, err := ca.Issue("x", 0, now); err == nil {
		t.Error("zero lifetime issued")
	}
	// A leaf never outlives its intermediate.
	late := ca.Intermediate.NotAfter.Add(-time.Hour)
	l, err = ca.Issue("x", 168*time.Hour, late)
	if err != nil || !l.Cert.NotAfter.Equal(ca.Intermediate.NotAfter) {
		t.Errorf("late issue: NotAfter %v, %v; want the intermediate's %v", l.Cert.NotAfter, err, ca.Intermediate.NotAfter)
	}
	if _, err := ca.Issue("x", time.Hour, ca.Intermediate.NotAfter.Add(time.Second)); err == nil {
		t.Error("issued under an expired intermediate")
	}
}

func TestNameConstraintRejectsForeignTrustDomain(t *testing.T) {
	ca, _ := newTestCA(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "x"},
		NotBefore: t0, NotAfter: t0.Add(time.Hour),
		URIs:        []*url.URL{{Scheme: "spiffe", Host: "other", Path: "/x"}},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Intermediate, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	inter := x509.NewCertPool()
	inter.AddCert(ca.Intermediate)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: ca.roots(), Intermediates: inter, CurrentTime: t0.Add(time.Minute),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	var cie x509.CertificateInvalidError
	if !errors.As(err, &cie) || cie.Reason != x509.CANotAuthorizedForThisName {
		t.Fatalf("leaf for spiffe://other/x verified: %v, want a name-constraint violation", err)
	}
}

func TestRenewIntermediate(t *testing.T) {
	ca, dir := newTestCA(t)
	later := t0.Add(300 * 24 * time.Hour)
	if err := RenewIntermediate(dir, rootOf(dir), "", []byte("wrong"), testPass, later); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("wrong root passphrase: %v", err)
	}
	if err := RenewIntermediate(dir, rootOf(dir), "", testPass, testPass, later); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("the intermediate passphrase for the root key: %v", err)
	}
	if err := RenewIntermediate(dir, dir, "", rootPass, testPass, later); err == nil || !strings.Contains(err.Error(), "inside") {
		t.Fatalf("root dir = pki dir: %v, want a refusal", err)
	}
	if err := RenewIntermediate(dir, rootOf(dir), "", rootPass, testPass, later); err != nil {
		t.Fatal(err)
	}
	renewed, err := LoadCA(dir, testPass)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.Intermediate.SerialNumber.Cmp(ca.Intermediate.SerialNumber) == 0 || !renewed.Intermediate.NotAfter.Equal(later.Add(IntermediateLifetime)) {
		t.Fatalf("intermediate not renewed: serial %v NotAfter %v", renewed.Intermediate.SerialNumber, renewed.Intermediate.NotAfter)
	}
	if !renewed.Root.Equal(ca.Root) {
		t.Fatal("renewal changed the root")
	}
	// The new intermediate key is encrypted with the intermediate passphrase.
	if _, err := readKey(filepath.Join(dir, IntermediateKeyFile), rootPass); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("intermediate key with the root passphrase: %v, want ErrPassphrase", err)
	}
	// A root key of another CA does not sign for this root.
	_, other := newTestCA(t)
	if err := RenewIntermediate(dir, rootOf(other), "", rootPass, testPass, later); err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("renewal with another CA's root key: %v", err)
	}
	if err := os.Remove(filepath.Join(rootOf(dir), RootKeyFile)); err != nil {
		t.Fatal(err)
	}
	if err := RenewIntermediate(dir, rootOf(dir), "", rootPass, testPass, later); err == nil {
		t.Fatal("renewed without the root key")
	}
}

func TestInspectCA(t *testing.T) {
	_, dir := newTestCA(t)
	rootKey := filepath.Join(rootOf(dir), RootKeyFile)
	st, err := InspectCA(dir, rootOf(dir), t0.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if st.RootKey != rootKey || st.RootKeyInPKIDir || st.ChainErr != nil || st.Intermediate.Subject.CommonName == "" {
		t.Fatalf("status %+v", st)
	}
	// Without a root dir to look in, only the pki dir is checked.
	if st, err := InspectCA(dir, "", t0.Add(24*time.Hour)); err != nil || st.RootKey != "" || st.RootKeyInPKIDir {
		t.Fatalf("status without --root-dir: %+v, %v", st, err)
	}
	// A root key in the pki dir is reported, wherever else one is.
	if err := os.Rename(rootKey, filepath.Join(dir, RootKeyFile)); err != nil {
		t.Fatal(err)
	}
	if !RootKeyInDir(dir) {
		t.Fatal("RootKeyInDir missed the root key")
	}
	st, err = InspectCA(dir, rootOf(dir), ca0(t, dir).Intermediate.NotAfter.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if st.RootKey != filepath.Join(dir, RootKeyFile) || !st.RootKeyInPKIDir || st.ChainErr == nil {
		t.Fatalf("expired intermediate, root key in the pki dir: %+v", st)
	}
	if err := os.Remove(filepath.Join(dir, RootKeyFile)); err != nil {
		t.Fatal(err)
	}
	if RootKeyInDir(dir) {
		t.Fatal("RootKeyInDir found a removed root key")
	}
	if _, err := InspectCA(t.TempDir(), "", t0); err == nil {
		t.Fatal("empty directory inspected without error")
	}
}

func ca0(t *testing.T, dir string) *CA {
	t.Helper()
	ca, err := LoadCA(dir, testPass)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// chainOf parses the certificate chain of m, as a peer would receive it.
func chainOf(t *testing.T, m *Material) []*x509.Certificate {
	t.Helper()
	var out []*x509.Certificate
	for _, der := range m.Cert.Certificate {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

// crashAt makes RenewIntermediate stop dead after step, as a crash would,
// until the test ends.
func crashAt(t *testing.T, step string) {
	t.Helper()
	renewStep = func(s string) error {
		if s == step {
			return errors.New("crash at " + s)
		}
		return nil
	}
	t.Cleanup(func() { renewStep = func(string) error { return nil } })
}

// TestRenewIntermediateCrashSafe: whatever step a renewal dies after, the
// CA still loads with a matching pair, and the next renewal works (after
// the operator removes the files of a renewal that never took effect).
func TestRenewIntermediateCrashSafe(t *testing.T) {
	later := t0.Add(300 * 24 * time.Hour)
	for _, tc := range []struct {
		step    string
		renewed bool // the crashed renewal took effect
	}{{"prepared", false}, {"key", true}} {
		t.Run(tc.step, func(t *testing.T) {
			old, dir := newTestCA(t)
			crashAt(t, tc.step)
			if err := RenewIntermediate(dir, rootOf(dir), "", rootPass, testPass, later); err == nil {
				t.Fatal("the crash hook did not fire")
			}
			renewStep = func(string) error { return nil }
			ca, err := LoadCA(dir, testPass)
			if err != nil {
				t.Fatalf("LoadCA after a crash at %s: %v", tc.step, err)
			}
			if renewed := ca.Intermediate.SerialNumber.Cmp(old.Intermediate.SerialNumber) != 0; renewed != tc.renewed {
				t.Fatalf("after a crash at %s: renewed %v, want %v", tc.step, renewed, tc.renewed)
			}
			if _, err := ca.Issue("x", time.Hour, later); err != nil {
				t.Fatalf("issue after recovery: %v", err)
			}
			if tc.renewed {
				// LoadCA put the certificate in place: a plain load sees it.
				if c, err := readCert(filepath.Join(dir, IntermediateFile)); err != nil || !c.Equal(ca.Intermediate) {
					t.Fatalf("%s not completed on disk: %v", IntermediateFile, err)
				}
			}
			err = RenewIntermediate(dir, rootOf(dir), "", rootPass, testPass, later)
			if !tc.renewed {
				// Prepared files are left for the operator: they may be
				// another renewal's, running now.
				if err == nil || !strings.Contains(err.Error(), "remove") {
					t.Fatalf("renewal over a prepared one: %v, want a refusal naming the files", err)
				}
				for _, f := range []string{IntermediateKeyFile + pendingSuffix, IntermediateFile + pendingSuffix} {
					if err := os.Remove(filepath.Join(dir, f)); err != nil {
						t.Fatal(err)
					}
				}
				err = RenewIntermediate(dir, rootOf(dir), "", rootPass, testPass, later)
			}
			if err != nil {
				t.Fatalf("renewal after recovery: %v", err)
			}
			if _, err := LoadCA(dir, testPass); err != nil {
				t.Fatalf("LoadCA after the next renewal: %v", err)
			}
		})
	}
}

func TestLoadCAMismatchHint(t *testing.T) {
	_, dir := newTestCA(t)
	other, _ := newTestCA(t)
	if err := os.WriteFile(filepath.Join(dir, IntermediateFile), certPEM(other.Intermediate), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCA(dir, testPass); err == nil || !strings.Contains(err.Error(), "renew-intermediate") {
		t.Fatalf("mismatched pair: %v, want a recovery hint", err)
	}
}

func TestInitCATightensAnExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pki")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := InitCA(dir, rootOf(dir), "", rootPass, testPass, t0); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o750 {
		t.Fatalf("pre-existing pki dir: %v, mode %v; want 0750", err, fi.Mode().Perm())
	}
}

// TestCAFileModesAndGroup: init and renewal set the modes exactly, whatever
// the umask, and give the pki files the pki directory's group (the
// orchestrator's, in Compose: it reads them through the group while the ca
// tool runs as a uid of its own).
func TestCAFileModesAndGroup(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	dir := filepath.Join(t.TempDir(), "pki")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A group of this process other than its own, if it has one.
	gid := os.Getgid()
	if groups, err := os.Getgroups(); err == nil {
		for _, g := range groups {
			if g != gid {
				gid = g
				break
			}
		}
	}
	if err := os.Chown(dir, -1, gid); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		for path, mode := range map[string]os.FileMode{
			dir: 0o750, filepath.Join(dir, RootFile): 0o644, filepath.Join(dir, IntermediateFile): 0o644,
			filepath.Join(dir, IntermediateKeyFile): 0o640,
			rootOf(dir):                             0o700, filepath.Join(rootOf(dir), RootFile): 0o644, filepath.Join(rootOf(dir), RootKeyFile): 0o600,
		} {
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != mode {
				t.Errorf("after %s, %s: mode %v, want %v", when, path, fi.Mode().Perm(), mode)
			}
			if g := int(fi.Sys().(*syscall.Stat_t).Gid); filepath.Dir(path) == dir && g != gid {
				t.Errorf("after %s, %s: group %d, want the pki directory's %d", when, path, g, gid)
			}
		}
	}
	if err := InitCA(dir, rootOf(dir), "", rootPass, testPass, t0); err != nil {
		t.Fatal(err)
	}
	check("init")
	if err := RenewIntermediate(dir, rootOf(dir), "", rootPass, testPass, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	check("renewal")
}

// TestFindRootKeys: a root key anywhere the orchestrator reads is found,
// under its own name or another one; intermediate keys, leaf keys, the
// skipped model store, deep or large files and links to directories are not.
func TestFindRootKeys(t *testing.T) {
	_, pkiDir := newTestCA(t)
	data := filepath.Dir(pkiDir)
	rootKey := readFile(t, filepath.Join(rootOf(pkiDir), RootKeyFile))
	write := func(rel string, data []byte) string {
		t.Helper()
		p := filepath.Join(filepath.Dir(pkiDir), rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// newTestCA's root dir lies in data: found by name.
	want := []string{filepath.Join(rootOf(pkiDir), RootKeyFile)}
	want = append(want,
		write("backup/ca.key", rootKey),                // renamed: found by content
		write("a/b/c/"+RootKeyFile, []byte("x")),       // depth 4
		write("pki.old/"+IntermediateKeyFile, rootKey), // the name does not excuse it
	)
	// An intermediate key under any name is not a root key.
	write("backup/intermediate.key.bak", readFile(t, filepath.Join(pkiDir, IntermediateKeyFile)))
	write("models/m/"+RootKeyFile, rootKey) // the skipped store
	write("a/b/c/d/"+RootKeyFile, rootKey)  // depth 5
	write("big.bin", append(rootKey, make([]byte, 1<<20)...))
	write("certs/caddy/.v1/key.pem", []byte("-----BEGIN PRIVATE KEY-----\n-----END PRIVATE KEY-----\n"))
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, RootKeyFile), rootKey, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(data, "link")); err != nil {
		t.Fatal(err)
	}
	// A link named root.key reads the key it points to.
	if err := os.Symlink(filepath.Join(outside, RootKeyFile), filepath.Join(data, "a", RootKeyFile)); err != nil {
		t.Fatal(err)
	}
	want = append(want, filepath.Join(data, "a", RootKeyFile))
	got := FindRootKeys(data, filepath.Join(data, "models"))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("FindRootKeys:\n got %q\nwant %q", got, want)
	}
	if got := FindRootKeys(filepath.Join(data, "missing")); len(got) != 0 {
		t.Fatalf("FindRootKeys of a missing dir: %q", got)
	}
}
