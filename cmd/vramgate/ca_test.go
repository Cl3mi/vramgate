package main

import (
	"bytes"
	"context"
	"errors"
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

// initCA runs `ca init` into a new directory and returns it.
func initCA(t *testing.T, pass string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pki")
	var out bytes.Buffer
	if err := run(context.Background(), func() {}, []string{"ca", "init", "--pki-dir", dir, "--passphrase-file", passFile(t, pass)}, &out, discard); err != nil {
		t.Fatalf("ca init: %v", err)
	}
	return dir
}

func TestCACommands(t *testing.T) {
	dir := initCA(t, "pw")
	ca := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(context.Background(), func() {}, append([]string{"ca"}, args...), &out, discard)
		return out.String(), err
	}
	if _, err := ca("init", "--pki-dir", dir, "--passphrase-file", passFile(t, "pw")); err == nil {
		t.Fatal("second init succeeded")
	}
	out, err := ca("status", "--pki-dir", dir)
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	for _, want := range []string{"root", "intermediate", "root key: present", "chain: ok"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
	if _, err := ca("renew-intermediate", "--pki-dir", dir, "--passphrase-file", passFile(t, "wrong")); err == nil {
		t.Fatal("renewed with a wrong passphrase")
	}
	before, _ := os.ReadFile(filepath.Join(dir, "intermediate.pem"))
	if out, err := ca("renew-intermediate", "--pki-dir", dir, "--passphrase-file", passFile(t, "pw")); err != nil {
		t.Fatalf("renew: %v\n%s", err, out)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "intermediate.pem")); bytes.Equal(before, after) {
		t.Fatal("renew-intermediate left the intermediate unchanged")
	}
	if err := os.Remove(filepath.Join(dir, "root.key")); err != nil {
		t.Fatal(err)
	}
	if out, _ := ca("status", "--pki-dir", dir); !strings.Contains(out, "root key: absent") {
		t.Errorf("status without the root key:\n%s", out)
	}
	if _, err := ca("status", "--pki-dir", t.TempDir()); err == nil {
		t.Fatal("status of an empty directory succeeded")
	}
	for _, args := range [][]string{{"init", "--pki-dir", t.TempDir()}, {"init", "--pki-dir", t.TempDir(), "--passphrase-file", "x", "extra"}, {"frobnicate"}, {}} {
		if _, err := ca(args...); !errors.Is(err, errUsage) {
			t.Errorf("ca %v: %v, want errUsage", args, err)
		}
	}
}
