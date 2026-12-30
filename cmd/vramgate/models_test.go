package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The test catalog's model, and one it no longer has.
const (
	keptEntry = "qwen-chat@9217f5db79a29953eb74d5343926648285ec7e67"
	oldEntry  = "qwen-chat@1111111111111111111111111111111111111111"
)

// storeWith creates a store holding the given entries, each with a manifest
// and a weight file.
func storeWith(t *testing.T, entries ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, e := range entries {
		id, rev, _ := strings.Cut(e, "@")
		p := filepath.Join(dir, filepath.FromSlash(e))
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		manifest := `{"model_id":"` + id + `","revision":"` + rev + `","files":[{"path":"w.gguf","size":4}]}`
		if err := os.WriteFile(filepath.Join(p, "manifest.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "w.gguf"), []byte("GGUF"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func gc(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(context.Background(), func() {}, append([]string{"models", "gc"}, args...), &out, discard)
	return out.String(), err
}

func TestModelsGC(t *testing.T) {
	cat := writeCatalog(t)
	dir := storeWith(t, keptEntry, oldEntry)

	out, err := gc(t, "--catalog", cat, "--store", dir, "--dry-run")
	if err != nil {
		t.Fatalf("gc --dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "would remove  "+oldEntry+"  model") || !strings.Contains(out, "would free") || strings.Contains(out, keptEntry) {
		t.Fatalf("gc --dry-run output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, oldEntry)); err != nil {
		t.Fatalf("a dry run removed %s: %v", oldEntry, err)
	}

	out, err = gc(t, "--catalog", cat, "--store", dir)
	if err != nil {
		t.Fatalf("gc: %v\n%s", err, out)
	}
	if !strings.Contains(out, "removed  "+oldEntry+"  model") || !strings.Contains(out, "freed") {
		t.Fatalf("gc output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, oldEntry)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s is still there: %v", oldEntry, err)
	}
	if _, err := os.Stat(filepath.Join(dir, keptEntry, "w.gguf")); err != nil {
		t.Fatalf("gc removed the catalog's model: %v", err)
	}

	out, err = gc(t, "--catalog", cat, "--store", dir)
	if err != nil || !strings.Contains(out, "nothing to remove") {
		t.Fatalf("second gc: %v\n%s", err, out)
	}
}

// TestModelsGCReportsWhatItKept: a partial pull whose pull is running is
// kept, and the command fails.
func TestModelsGCReportsWhatItKept(t *testing.T) {
	dir := t.TempDir()
	partial := filepath.Join(dir, ".partial", oldEntry)
	if err := os.MkdirAll(partial, 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(partial+".lock", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: fds fit in int
		t.Fatal(err)
	}
	out, err := gc(t, "--catalog", writeCatalog(t), "--store", dir)
	if err == nil || !strings.Contains(err.Error(), "1 entry not removed") {
		t.Fatalf("gc = %v, want 1 entry not removed\n%s", err, out)
	}
	if !strings.Contains(out, "kept  .partial/"+oldEntry+"  partial pull") || !strings.Contains(out, "already in progress") {
		t.Fatalf("gc output:\n%s", out)
	}
	if _, err := os.Stat(partial); err != nil {
		t.Fatalf("gc removed a partial pull under its lock: %v", err)
	}
}

func TestModelsGCRefuses(t *testing.T) {
	dir := storeWith(t, oldEntry)
	empty := filepath.Join(t.TempDir(), "empty.yaml")
	if err := os.WriteFile(empty, []byte("version: 1\nmodels: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args  []string
		usage bool
		want  string
	}{
		// The default catalog would remove another catalog's models.
		{[]string{"--store", dir}, true, "--catalog"},
		{[]string{"--catalog", writeCatalog(t), "--store", dir, "extra"}, true, "unexpected argument"},
		{[]string{"--catalog", writeCatalog(t), "--store", dir, "extra", "--dry-run"}, true, "unexpected argument"},
		{[]string{"--catalog", empty, "--store", dir}, false, "no models"},
	} {
		out, err := gc(t, c.args...)
		if err == nil || errors.Is(err, errUsage) != c.usage || !strings.Contains(err.Error(), c.want) {
			t.Errorf("gc %v = %v (usage %v), want an error with %q", c.args, err, errors.Is(err, errUsage), c.want)
		}
		if strings.Contains(out, "removed") {
			t.Errorf("gc %v removed something:\n%s", c.args, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, oldEntry)); err != nil {
		t.Fatalf("a refused gc removed %s: %v", oldEntry, err)
	}
}

// imageCatalog is a catalog with a model whose weights are in its image.
const imageCatalog = `version: 1
models:
  - id: doc
    modality: document
    runtime: docling
    image: quay.io/docling-project/docling-serve-cu128:v1.39.0@sha256:16085398144b51996062d664a7a2420da80d08d1bcce12b2dac2f5513db8b797
    vram_estimate_mib: 2048
`

func TestModelsImageOnly(t *testing.T) {
	cat := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(cat, []byte(imageCatalog), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var out bytes.Buffer
	// No hub is reachable at this endpoint: nothing may be fetched.
	if err := run(context.Background(), func() {}, []string{"models", "pull", "--catalog", cat, "--store", dir,
		"--hf-endpoint", "http://127.0.0.1:1", "--all"}, &out, discard); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if want := "doc@sha256:16085398144b: weights are in the image\n"; out.String() != want {
		t.Errorf("pull printed %q, want %q", out.String(), want)
	}
	out.Reset()
	if err := run(context.Background(), func() {}, []string{"models", "list", "--catalog", cat, "--store", dir}, &out, discard); err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out.String(), "sha256:16085398144b  in image") {
		t.Errorf("list:\n%s", out.String())
	}
}
