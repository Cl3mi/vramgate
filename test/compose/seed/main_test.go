package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/adapter/speaches"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/store"
)

const testCatalog = "../catalog.yaml"

func TestSeedWritesVerifiedEntries(t *testing.T) {
	dir := t.TempDir()
	for range 2 { // a second run finds the entries and changes nothing
		if err := seed(testCatalog, dir); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	cat, err := catalog.Load(testCatalog)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(dir)
	seeded := 0
	for _, m := range cat.Models {
		if m.InImage() {
			continue
		}
		seeded++
		man, err := st.Manifest(m)
		if err != nil {
			t.Fatalf("%s: %v", m.ID, err)
		}
		if len(man.Files) != len(m.Source.Include) {
			t.Errorf("%s: %d files, want %d", m.ID, len(man.Files), len(m.Source.Include))
		}
		if m.Runtime == "speaches" {
			// The adapter finds the Hugging Face cache view the pull built.
			if _, err := (speaches.Adapter{}).ContainerSpec(m, st.Dir(m), adapter.Params{}); err != nil {
				t.Errorf("%s: %v", m.ID, err)
			}
		}
	}
	if seeded == len(cat.Models) {
		t.Error("the catalog has no model whose weights are in its image: skipping them is untested")
	}
}

func TestSeedRefusesUnknownFormats(t *testing.T) {
	data, err := os.ReadFile(testCatalog)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "catalog.yaml")
	bad := strings.Replace(string(data), "include: [fake-chat.gguf]", "include: [fake-chat.gguf, weights.onnx]", 1)
	if err := os.WriteFile(p, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := seed(p, t.TempDir()); err == nil || !strings.Contains(err.Error(), "weights.onnx") {
		t.Fatalf("seed: %v, want an error naming weights.onnx", err)
	}
}

func TestMemHubOpenOffsets(t *testing.T) {
	h := memHub{"org/m": {"a.json": []byte("{}")}}
	if _, _, err := h.Open(context.Background(), "org/m", "rev", "a.json", 3); err == nil {
		t.Error("offset past the end: want an error, not a panic")
	}
	rc, off, err := h.Open(context.Background(), "org/m", "rev", "a.json", 1)
	if err != nil || off != 1 {
		t.Fatalf("Open at 1: offset %d, %v", off, err)
	}
	b, _ := io.ReadAll(rc)
	if string(b) != "}" {
		t.Errorf("Open at 1 read %q, want %q", b, "}")
	}
}
