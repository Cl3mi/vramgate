package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Cl3mi/vramgate/internal/catalog"
)

// HubViewDir is the directory holding the Hugging Face cache view of the
// model files in modelDir (see Store.HubDir).
func HubViewDir(modelDir string) string {
	return modelDir + ".hub"
}

// HubRepoDir is the name the Hugging Face cache gives the directory of a
// model repo: "org/name" becomes "models--org--name".
func HubRepoDir(repo string) string {
	return "models--" + strings.ReplaceAll(repo, "/", "--")
}

// HubDir is the Hugging Face cache view of m: a directory laid out like
// HF_HUB_CACHE, for runtimes (speaches) that only find models there:
//
//	<root>/<id>@<rev>.hub/models--<org>--<name>/refs/main          (the revision)
//	<root>/<id>@<rev>.hub/models--<org>--<name>/snapshots/<rev>/…  (the files)
//
// The files are hard links to the verified files in Dir(m), so the view
// costs no space and cannot differ from what was verified. The hub cache
// itself would use symlinks into a blobs directory; runtimes resolve real
// files as well.
func (s *Store) HubDir(m catalog.Model) string {
	return HubViewDir(s.Dir(m))
}

func (s *Store) hasHubView(m catalog.Model) bool {
	_, err := os.Stat(s.HubDir(m))
	return err == nil
}

// ensureHubView builds the view of m unless it exists. The caller holds
// m's pull lock.
func (s *Store) ensureHubView(m catalog.Model, man Manifest) error {
	if s.hasHubView(m) {
		return nil
	}
	return s.buildHubView(m, man)
}

// buildHubView (re)builds the view of m from the files in its manifest. It
// is built in a temporary directory in .partial and renamed into place, so
// a crash never leaves a half-built view at HubDir. The caller holds m's
// pull lock (lockPull, which creates .partial): models gc removes a
// temporary directory left by a crash only under that lock.
func (s *Store) buildHubView(m catalog.Model, man Manifest) error {
	tmp, err := os.MkdirTemp(filepath.Join(s.root, partialDir), dirName(m)+".hub-")
	if err != nil {
		return fmt.Errorf("hub view: %w", err)
	}
	defer os.RemoveAll(tmp) // a no-op once renamed
	repo := filepath.Join(tmp, HubRepoDir(m.Source.Repo))
	snap := filepath.Join(repo, "snapshots", m.Source.Revision)
	if err := os.MkdirAll(filepath.Join(repo, "refs"), 0o755); err != nil { //nolint:gosec // G301: see Pull
		return fmt.Errorf("hub view: %w", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "refs", "main"), []byte(m.Source.Revision), 0o644); err != nil { //nolint:gosec // G306: see Pull
		return fmt.Errorf("hub view: %w", err)
	}
	for _, f := range man.Files {
		dst := filepath.Join(snap, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil { //nolint:gosec // G301: see Pull
			return fmt.Errorf("hub view: %w", err)
		}
		if err := os.Link(filepath.Join(s.Dir(m), filepath.FromSlash(f.Path)), dst); err != nil {
			return fmt.Errorf("hub view: %w", err)
		}
	}
	if err := chmodTree(tmp); err != nil {
		return fmt.Errorf("hub view: %w", err)
	}
	if err := os.Rename(tmp, s.HubDir(m)); err != nil {
		if errors.Is(err, fs.ErrExist) { // made meanwhile without the lock (an older vramgate)
			return nil
		}
		return fmt.Errorf("hub view: %w", err)
	}
	return syncDir(s.root)
}
