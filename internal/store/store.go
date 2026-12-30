// Package store manages the local model store: verified model weights on local
// disk, one directory per model revision, each described by a manifest.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
)

const (
	manifestName = "manifest.json"
	partialDir   = ".partial"
)

// ErrNotFound means the model revision has not been pulled.
var ErrNotFound = errors.New("model not in store")

// FileEntry is one verified file of a pulled model.
type FileEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest records what was pulled for a model revision. Its presence marks
// the revision as complete and verified.
type Manifest struct {
	ModelID  string      `json:"model_id"`
	Repo     string      `json:"repo"`
	Revision string      `json:"revision"`
	PulledAt time.Time   `json:"pulled_at"`
	Files    []FileEntry `json:"files"`
}

// Store is a model store rooted at a directory.
type Store struct {
	root string
}

// New returns the store rooted at root. root should be absolute; it becomes a
// Docker bind-mount source.
func New(root string) *Store {
	return &Store{root: root}
}

func dirName(m catalog.Model) string {
	return m.ID + "@" + m.Source.Revision
}

// Dir is the directory holding the weights of m.
func (s *Store) Dir(m catalog.Model) string {
	return filepath.Join(s.root, dirName(m))
}

func (s *Store) partial(m catalog.Model) string {
	return filepath.Join(s.root, partialDir, dirName(m))
}

// Manifest returns the manifest of m, or ErrNotFound if m is not pulled.
func (s *Store) Manifest(m catalog.Model) (Manifest, error) {
	man, err := readManifest(s.Dir(m))
	if err != nil {
		return Manifest{}, err
	}
	if man.ModelID != m.ID || man.Revision != m.Source.Revision {
		return Manifest{}, fmt.Errorf("manifest in %s is for %s@%s", s.Dir(m), man.ModelID, man.Revision)
	}
	return man, nil
}

// Has reports whether m is pulled and complete. A model whose weights are
// in its image (catalog.Model.InImage) needs nothing from the store.
func (s *Store) Has(m catalog.Model) bool {
	if m.InImage() {
		return true
	}
	_, err := s.Manifest(m)
	return err == nil
}

// List returns the manifests of every complete model in the store.
func (s *Store) List() ([]Manifest, error) {
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list store: %w", err)
	}
	var out []Manifest
	for _, e := range entries {
		if !e.IsDir() || e.Name() == partialDir {
			continue
		}
		man, err := readManifest(filepath.Join(s.root, e.Name()))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, man)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ModelID != out[j].ModelID {
			return out[i].ModelID < out[j].ModelID
		}
		return out[i].Revision < out[j].Revision
	})
	return out, nil
}

func readManifest(dir string) (Manifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, manifestName))
	if errors.Is(err, fs.ErrNotExist) {
		return Manifest{}, ErrNotFound
	}
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest: %w", err)
	}
	var man Manifest
	if err := json.Unmarshal(data, &man); err != nil {
		return Manifest{}, fmt.Errorf("decode manifest in %s: %w", dir, err)
	}
	return man, nil
}

// writeManifest writes the manifest durably: temp file, fsync, rename.
func writeManifest(dir string, man Manifest) error {
	data, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, manifestName+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644) //nolint:gosec // G302: runtimes read the store as an unprivileged user
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, manifestName)); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir fsyncs a directory so that a preceding rename survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
