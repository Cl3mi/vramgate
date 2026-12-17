// Package state persists the desired state of a vramgate node: how each model
// is activated, where each alias points, and the VRAM each model was measured
// to use. The file is written atomically so a crash never leaves it torn.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const version = 1

// Mode is how a model is activated.
type Mode string

const (
	// OnDemand models load on their first request and may be evicted when idle.
	OnDemand Mode = "on-demand"
	// Pinned models stay loaded and are never evicted.
	Pinned Mode = "pinned"
	// Disabled models are not served.
	Disabled Mode = "disabled"
)

// Valid reports whether m is a known mode.
func (m Mode) Valid() bool {
	return m == OnDemand || m == Pinned || m == Disabled
}

// File is the persisted desired state. Models missing from Modes are
// on-demand; aliases missing from Aliases use the catalog default.
type File struct {
	Version int               `json:"version"`
	Modes   map[string]Mode   `json:"modes"`
	Aliases map[string]string `json:"aliases"`
	// LearnedMiB is keyed by "<model id>@<revision>": a new revision is
	// measured afresh.
	LearnedMiB map[string]int `json:"learned_mib"`
}

// LearnedKey is the LearnedMiB key of a model revision.
func LearnedKey(id, revision string) string { return id + "@" + revision }

// Load reads the state file. A missing file is an empty state.
func Load(path string) (File, error) {
	f := File{Version: version, Modes: map[string]Mode{}, Aliases: map[string]string{}, LearnedMiB: map[string]int{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return File{}, fmt.Errorf("read state: %w", err)
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return File{}, fmt.Errorf("decode state %s: %w", path, err)
	}
	if f.Version != version {
		return File{}, fmt.Errorf("state %s: unsupported version %d (want %d)", path, f.Version, version)
	}
	for id, m := range f.Modes {
		if !m.Valid() {
			return File{}, fmt.Errorf("state %s: model %s has unknown mode %q", path, id, m)
		}
	}
	if f.Modes == nil {
		f.Modes = map[string]Mode{}
	}
	if f.Aliases == nil {
		f.Aliases = map[string]string{}
	}
	if f.LearnedMiB == nil {
		f.LearnedMiB = map[string]int{}
	}
	return f, nil
}

// Save writes the state file durably: temp file, fsync, rename, fsync dir.
func Save(path string, f File) error {
	f.Version = version
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	// The rename has already taken effect: if the directory sync fails, the
	// new state is in place but may not survive a power loss.
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("sync state dir: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync state dir: %w", err)
	}
	return nil
}
