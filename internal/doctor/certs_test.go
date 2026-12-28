package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/pki"
)

func TestMain(m *testing.M) {
	restore := pki.SetKDFIterationsForTest(1000)
	code := m.Run()
	restore()
	os.Exit(code)
}

var (
	imageA = "ghcr.io/ggml-org/llama.cpp:server-cuda@sha256:" + strings.Repeat("a", 64)
	imageB = "ghcr.io/huggingface/tei@sha256:" + strings.Repeat("b", 64)
)

var testCatalog = `version: 1
aliases: {chat: qwen}
models:
  - id: qwen
    modality: chat
    runtime: llamacpp
    image: ` + imageA + `
    source: {repo: Qwen/Qwen2.5-0.5B-Instruct-GGUF, revision: 9217f5db79a29953eb74d5343926648285ec7e67, include: [q.gguf]}
    vram_estimate_mib: 1024
  - id: bge
    modality: embed
    runtime: tei
    image: ` + imageB + `
    source: {repo: BAAI/bge-small-en-v1.5, revision: 5c38ec7c405ec4b44b94cc5a9bb96e735b38267a, include: [model.safetensors]}
    vram_estimate_mib: 1024
`

func writeCatalog(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// newCA makes a CA in a pki dir at time at and returns the dir and the CA.
func newCA(t *testing.T, at time.Time) (string, *pki.CA) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pki")
	if err := pki.InitCA(dir, filepath.Join(t.TempDir(), "root"), "", []byte("root pw"), []byte("pw"), at); err != nil {
		t.Fatal(err)
	}
	ca, err := pki.LoadCA(dir, []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	return dir, ca
}

func publish(t *testing.T, ca *pki.CA, certs, service string, ttl time.Duration, at time.Time) {
	t.Helper()
	l, err := ca.Issue(service, ttl, at)
	if err != nil {
		t.Fatal(err)
	}
	if err := pki.Publish(certs, service, l); err != nil {
		t.Fatal(err)
	}
}

func TestCheckCA(t *testing.T) {
	dir, _ := newCA(t, now)
	expect(t, run(t, checkCA, &Env{PKIDir: dir}), OK, "intermediate until 2027-12-28")
	// 20 days before the intermediate (1 year) expires.
	soon := now.AddDate(1, 0, -20)
	expect(t, run(t, checkCA, &Env{PKIDir: dir, Now: func() time.Time { return soon }}), Warn, "expires in 20 days")
	later := now.AddDate(1, 0, 1)
	expect(t, run(t, checkCA, &Env{PKIDir: dir, Now: func() time.Time { return later }}), Fail, "intermediate")
	expect(t, run(t, checkCA, &Env{PKIDir: filepath.Join(t.TempDir(), "none")}), Skip, "no CA")
	expect(t, run(t, checkCA, &Env{PKIDir: filepath.Join(t.TempDir(), "none")}), Skip, "pass --pki-dir")
	if err := os.WriteFile(filepath.Join(dir, pki.RootKeyFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	expect(t, run(t, checkCA, &Env{PKIDir: dir}), Warn, "root key")
	// Another root: the intermediate does not chain to it.
	other, _ := newCA(t, now)
	data, err := os.ReadFile(filepath.Join(other, pki.RootFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, pki.RootFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	expect(t, run(t, checkCA, &Env{PKIDir: dir}), Fail, "does not verify")
}

func TestCheckLeaves(t *testing.T) {
	dir, ca := newCA(t, now)
	certs := t.TempDir()
	publish(t, ca, certs, "caddy", 168*time.Hour, now)
	publish(t, ca, certs, "litellm", 168*time.Hour, now.Add(-time.Hour))
	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: certs}), OK, "caddy, litellm: the first expires in 6d23h")

	// 47 hours left of 7 days: the 48 h warning.
	at := now.Add(121 * time.Hour)
	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: certs, Now: func() time.Time { return at }}), Warn, "litellm expires in 46h")
	expired := now.Add(8 * 24 * time.Hour)
	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: certs, Now: func() time.Time { return expired }}), Fail, "caddy expired")

	// Short leaves (the compose test's): warn at a quarter of the life.
	short := t.TempDir()
	publish(t, ca, short, "prometheus", time.Hour, now)
	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: short, Now: func() time.Time { return now.Add(30 * time.Minute) }}), OK, "prometheus")
	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: short, Now: func() time.Time { return now.Add(50 * time.Minute) }}), Warn, "prometheus expires in 10m")

	// A leaf of another CA: stale after a new ca init.
	_, otherCA := newCA(t, now)
	stale := t.TempDir()
	publish(t, otherCA, stale, "caddy", 168*time.Hour, now)
	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: stale}), Fail, "does not chain to the CA")

	broken := t.TempDir()
	if err := os.MkdirAll(filepath.Join(broken, "caddy"), 0o700); err != nil {
		t.Fatal(err)
	}
	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: broken}), Fail, "caddy")

	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: filepath.Join(t.TempDir(), "none")}), Skip, "no certificates")
	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: filepath.Join(t.TempDir(), "none")}), Skip, "pass --mtls-certs-dir")
	expect(t, run(t, checkLeaves, &Env{PKIDir: dir, CertsDir: t.TempDir()}), Skip, "no certificates")
}
