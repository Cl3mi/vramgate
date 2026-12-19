package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cl3mi/vramgate/internal/pki"
)

func TestMain(m *testing.M) {
	// Fewer PBKDF2 rounds: CA files are created and read in many tests.
	pki.SetKDFIterationsForTest(1000)
	os.Exit(m.Run())
}

// passFile writes a passphrase file and returns its path.
func passFile(t *testing.T, pass string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca_passphrase")
	if err := os.WriteFile(p, []byte(pass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// initCA runs `ca init` into a new pki directory, with the root key in
// rootOf(dir), and returns the pki directory.
func initCA(t *testing.T, pass string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pki")
	var out bytes.Buffer
	if err := run(context.Background(), func() {}, []string{"ca", "init", "--pki-dir", dir, "--root-dir", rootOf(dir),
		"--passphrase-file", passFile(t, pass), "--root-passphrase-file", passFile(t, "root "+pass)}, &out, discard); err != nil {
		t.Fatalf("ca init: %v", err)
	}
	return dir
}

// rootOf is the root key directory of a CA made by initCA.
func rootOf(dir string) string { return filepath.Join(filepath.Dir(dir), "root") }

func TestCACommands(t *testing.T) {
	dir := initCA(t, "pw")
	root := rootOf(dir)
	ca := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(context.Background(), func() {}, append([]string{"ca"}, args...), &out, discard)
		return out.String(), err
	}
	renew := func(pass, rootPass string) (string, error) {
		return ca("renew-intermediate", "--pki-dir", dir, "--root-dir", root, "--passphrase-file", passFile(t, pass), "--root-passphrase-file", passFile(t, rootPass))
	}
	if _, err := ca("init", "--pki-dir", dir, "--root-dir", root, "--passphrase-file", passFile(t, "pw"), "--root-passphrase-file", passFile(t, "root pw")); err == nil {
		t.Fatal("second init succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, "root.key")); !os.IsNotExist(err) {
		t.Fatalf("ca init put the root key into the pki dir: %v", err)
	}
	out, err := ca("status", "--pki-dir", dir, "--root-dir", root)
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	for _, want := range []string{"root", "intermediate", "root key: " + filepath.Join(root, "root.key"), "chain: ok"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
	if out, err := ca("status", "--pki-dir", dir); err != nil || !strings.Contains(out, "root key: not in "+dir) {
		t.Errorf("status without --root-dir: %v\n%s", err, out)
	}
	if _, err := renew("pw", "wrong"); err == nil {
		t.Fatal("renewed with a wrong root passphrase")
	}
	if _, err := renew("pw", "pw"); err == nil {
		t.Fatal("renewed with the intermediate passphrase for the root key")
	}
	before, _ := os.ReadFile(filepath.Join(dir, "intermediate.pem"))
	if out, err := renew("pw", "root pw"); err != nil {
		t.Fatalf("renew: %v\n%s", err, out)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "intermediate.pem")); bytes.Equal(before, after) {
		t.Fatal("renew-intermediate left the intermediate unchanged")
	}
	// The orchestrator loads the renewed intermediate with its passphrase.
	if _, err := pki.LoadCA(dir, []byte("pw")); err != nil {
		t.Fatalf("load the renewed CA: %v", err)
	}
	// Off the box: status says so.
	if err := os.Rename(root, root+".offline"); err != nil {
		t.Fatal(err)
	}
	if out, err := ca("status", "--pki-dir", dir, "--root-dir", root); err != nil || !strings.Contains(out, "root key: not on this box") {
		t.Errorf("status with the root key away: %v\n%s", err, out)
	}
	// In the pki dir, the orchestrator could read it: status fails.
	if err := os.Rename(filepath.Join(root+".offline", "root.key"), filepath.Join(dir, "root.key")); err != nil {
		t.Fatal(err)
	}
	if out, err := ca("status", "--pki-dir", dir); err == nil || !strings.Contains(out, "root key: "+filepath.Join(dir, "root.key")) {
		t.Errorf("status with the root key in the pki dir: %v, want a failure naming it\n%s", err, out)
	}
	if _, err := ca("status", "--pki-dir", t.TempDir()); err == nil {
		t.Fatal("status of an empty directory succeeded")
	}
	// --data-dir: the root key directory must lie outside it.
	data := t.TempDir()
	if out, err := ca("init", "--pki-dir", filepath.Join(data, "pki"), "--root-dir", filepath.Join(data, "ca-root"), "--data-dir", data,
		"--passphrase-file", passFile(t, "pw"), "--root-passphrase-file", passFile(t, "root pw")); err == nil || !strings.Contains(err.Error(), "data directory") {
		t.Errorf("init with the root dir in --data-dir: %v, want a refusal\n%s", err, out)
	}
	if out, err := ca("init", "--pki-dir", filepath.Join(data, "pki"), "--root-dir", filepath.Join(t.TempDir(), "ca-root"), "--data-dir", data,
		"--passphrase-file", passFile(t, "pw"), "--root-passphrase-file", passFile(t, "root pw")); err != nil {
		t.Errorf("init with the root dir outside --data-dir: %v\n%s", err, out)
	}
	if out, err := ca("renew-intermediate", "--pki-dir", dir, "--root-dir", root+".offline", "--data-dir", filepath.Dir(dir),
		"--passphrase-file", passFile(t, "pw"), "--root-passphrase-file", passFile(t, "root pw")); err == nil || !strings.Contains(err.Error(), "data directory") {
		t.Errorf("renew with the root dir in --data-dir: %v, want a refusal\n%s", err, out)
	}
	other := t.TempDir()
	for _, args := range [][]string{
		{"init", "--pki-dir", other, "--root-dir", rootOf(other), "--root-passphrase-file", "y"},
		{"init", "--pki-dir", other, "--root-dir", rootOf(other), "--passphrase-file", "x"},
		{"init", "--pki-dir", other, "--passphrase-file", "x", "--root-passphrase-file", "y"},
		{"init", "--pki-dir", other, "--root-dir", rootOf(other), "--passphrase-file", "x", "--root-passphrase-file", "y", "extra"},
		{"renew-intermediate", "--pki-dir", other, "--passphrase-file", "x", "--root-passphrase-file", "y"},
		{"renew-intermediate", "--pki-dir", other, "--root-dir", rootOf(other), "--passphrase-file", "x"},
		{"status", "--root-passphrase-file", "y"},
		{"frobnicate"}, {},
	} {
		if _, err := ca(args...); exitCode(err) != 2 {
			t.Errorf("ca %v: %v, want a usage error", args, err)
		}
	}
}
