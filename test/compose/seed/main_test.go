package main

import (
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
	for _, m := range cat.Models {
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
