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
	"testing"
	"time"
)

var (
	testPass = []byte("test passphrase")
	t0       = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
)

// newTestCA initialises a CA in a temporary directory and loads it.
func newTestCA(t *testing.T) (*CA, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pki")
	if err := InitCA(dir, testPass, t0); err != nil {
		t.Fatal(err)
	}
	ca, err := LoadCA(dir, testPass)
	if err != nil {
		t.Fatal(err)
	}
	return ca, dir
}

func TestInitCA(t *testing.T) {
	ca, dir := newTestCA(t)
	for name, mode := range map[string]os.FileMode{RootFile: 0o644, RootKeyFile: 0o600, IntermediateFile: 0o644, IntermediateKeyFile: 0o600} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, mode %v; want %v", name, err, fi.Mode().Perm(), mode)
		}
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("pki dir: %v, mode %v; want 0700", err, fi.Mode().Perm())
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
	if err := InitCA(dir, testPass, t0); err == nil {
		t.Fatal("second init overwrote the CA")
	}
	if _, err := LoadCA(dir, []byte("wrong")); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("wrong passphrase: %v, want ErrPassphrase", err)
	}
}

func TestInitCARefusesPartialDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, IntermediateKeyFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InitCA(dir, testPass, t0); err == nil {
		t.Fatal("init over an existing intermediate key succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, RootFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused init left %s behind: %v", RootFile, err)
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
	if err := RenewIntermediate(dir, []byte("wrong"), later); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	if err := RenewIntermediate(dir, testPass, later); err != nil {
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
	if err := os.Remove(filepath.Join(dir, RootKeyFile)); err != nil {
		t.Fatal(err)
	}
	if err := RenewIntermediate(dir, testPass, later); err == nil {
		t.Fatal("renewed without the root key")
	}
}

func TestInspectCA(t *testing.T) {
	_, dir := newTestCA(t)
	st, err := InspectCA(dir, t0.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !st.RootKeyPresent || st.ChainErr != nil || st.Intermediate.Subject.CommonName == "" {
		t.Fatalf("status %+v", st)
	}
	if err := os.Remove(filepath.Join(dir, RootKeyFile)); err != nil {
		t.Fatal(err)
	}
	st, err = InspectCA(dir, ca0(t, dir).Intermediate.NotAfter.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if st.RootKeyPresent || st.ChainErr == nil {
		t.Fatalf("expired intermediate without root key: %+v", st)
	}
	if _, err := InspectCA(t.TempDir(), t0); err == nil {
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
			if err := RenewIntermediate(dir, testPass, later); err == nil {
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
			err = RenewIntermediate(dir, testPass, later)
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
				err = RenewIntermediate(dir, testPass, later)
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
	if err := InitCA(dir, testPass, t0); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("pre-existing pki dir: %v, mode %v; want 0700", err, fi.Mode().Perm())
	}
}
