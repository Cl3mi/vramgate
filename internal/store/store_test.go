package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
)

func testModel() catalog.Model {
	return catalog.Model{ID: "m1", Source: catalog.Source{Repo: "org/m1", Revision: strings.Repeat("a", 40)}}
}

func TestManifestNotFound(t *testing.T) {
	s := New(t.TempDir())
	if _, err := s.Manifest(testModel()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if s.Has(testModel()) {
		t.Fatal("Has reported true for an empty store")
	}
}

func TestManifestRoundTripAndList(t *testing.T) {
	s := New(t.TempDir())
	m := testModel()
	if err := os.MkdirAll(s.Dir(m), 0o755); err != nil {
		t.Fatal(err)
	}
	want := Manifest{
		ModelID:  "m1",
		Repo:     "org/m1",
		Revision: m.Source.Revision,
		PulledAt: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC),
		Files:    []FileEntry{{Path: "w.gguf", Size: 3, SHA256: "abc"}},
	}
	if err := writeManifest(s.Dir(m), want); err != nil {
		t.Fatalf("writeManifest: %v", err)
	}
	got, err := s.Manifest(m)
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if !got.PulledAt.Equal(want.PulledAt) {
		t.Fatalf("PulledAt = %v, want %v", got.PulledAt, want.PulledAt)
	}
	got.PulledAt = want.PulledAt
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Manifest = %+v, want %+v", got, want)
	}
	if !s.Has(m) {
		t.Fatal("Has = false after writing a manifest")
	}
	list, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ModelID != "m1" {
		t.Fatalf("List = %+v, want one manifest for m1", list)
	}
}

func TestManifestRevisionMismatch(t *testing.T) {
	s := New(t.TempDir())
	m := testModel()
	if err := os.MkdirAll(s.Dir(m), 0o755); err != nil {
		t.Fatal(err)
	}
	other := Manifest{ModelID: "m1", Repo: "org/m1", Revision: strings.Repeat("b", 40)}
	if err := writeManifest(s.Dir(m), other); err != nil {
		t.Fatal(err)
	}
	_, err := s.Manifest(m)
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want a mismatch error", err)
	}
}

func TestListSkipsPartialAndIncomplete(t *testing.T) {
	s := New(t.TempDir())
	if err := os.MkdirAll(s.partial(testModel()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.Dir(testModel()), 0o755); err != nil { // no manifest yet
		t.Fatal(err)
	}
	list, err := s.List()
	if err != nil || len(list) != 0 {
		t.Fatalf("List = %+v, %v; want empty", list, err)
	}
}

func TestWriteManifestLeavesNoTempFile(t *testing.T) {
	s := New(t.TempDir())
	m := testModel()
	if err := os.MkdirAll(s.Dir(m), 0o755); err != nil {
		t.Fatal(err)
	}
	first := Manifest{ModelID: "m1", Repo: "org/m1", Revision: m.Source.Revision}
	if err := writeManifest(s.Dir(m), first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(m), manifestName+".tmp")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("temp file still exists: %v", err)
	}
	second := first
	second.Files = []FileEntry{{Path: "x.gguf", Size: 1, SHA256: "def"}}
	if err := writeManifest(s.Dir(m), second); err != nil {
		t.Fatalf("second writeManifest: %v", err)
	}
	got, err := s.Manifest(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || got.Files[0].Path != "x.gguf" {
		t.Fatalf("Manifest = %+v, want the second manifest", got)
	}
}

func TestManifestCorruptIsNotNotFound(t *testing.T) {
	s := New(t.TempDir())
	m := testModel()
	if err := os.MkdirAll(s.Dir(m), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(m), manifestName), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := s.Manifest(m)
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want a decode error", err)
	}
	if s.Has(m) {
		t.Fatal("Has = true for a corrupt manifest")
	}
}

func TestHasImageOnly(t *testing.T) {
	m := catalog.Model{ID: "doc", Runtime: "docling", Image: "img@sha256:" + strings.Repeat("d", 64)}
	if !New(t.TempDir()).Has(m) {
		t.Fatal("a model whose weights are in its image is not in the store")
	}
}
