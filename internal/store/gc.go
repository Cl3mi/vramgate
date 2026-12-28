package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/Cl3mi/vramgate/internal/catalog"
)

// Kinds of Garbage.
const (
	KindModel          = "model"            // <id>@<rev>/ with its manifest
	KindInvalid        = "invalid"          // <id>@<rev>/ without a valid manifest (a crash, a manual copy)
	KindHubView        = "hub view"         // <id>@<rev>.hub/
	KindPartialPull    = "partial pull"     // .partial/<id>@<rev>/: an interrupted pull
	KindPartialHubView = "partial hub view" // .partial/<id>@<rev>.hub-*/: a hub view left half-built
)

// Garbage is a store entry that no catalog model references, or a hub
// view's build directory, which only a crash leaves and nothing uses.
type Garbage struct {
	// Path is relative to the store root, with slashes: "<id>@<rev>",
	// "<id>@<rev>.hub", ".partial/<id>@<rev>" or ".partial/<id>@<rev>.hub-…".
	Path string
	Kind string
	// Bytes is the size of its regular files. A file with several links in
	// the list (a hub view's files are hard links to its entry's) counts
	// once, at its first entry.
	Bytes int64
	// Err says why the entry was not removed: a pull of it holds the lock
	// (ErrPullInProgress), or the removal failed.
	Err error

	ref string // the "<id>@<rev>" whose pull lock covers the entry
}

// GC removes the store entries that no model of keep references (by id and
// pinned revision), and the hub views' build directories that crashes left,
// and returns them, sorted by path; with dryRun it only returns them, with
// Err set for those it would not remove.
//
// Only real directories named as the store names its own are candidates:
// <id>@<rev> and <id>@<rev>.hub in the root, <id>@<rev> and
// <id>@<rev>.hub-* in .partial. Files, symbolic links and every other name
// are left alone, and links inside a removed entry are removed, never
// followed. Every entry is removed only while GC holds the pull lock of its
// <id>@<rev>, which a pull holds from its start through the rename into the
// store and the hub view's build, so a running pull keeps its files. The
// lock files themselves stay (removing one while a pull opens it would let
// two pulls hold the lock). A real run also makes .partial 0700, as a pull
// does (securePartial).
//
// GC does not know which models a running gateway serves: it is safe while
// the gateway runs with the same catalog, which never uses what GC removes.
func (s *Store) GC(keep []catalog.Model, dryRun bool) ([]Garbage, error) {
	refs := make(map[string]bool, len(keep))
	for _, m := range keep {
		refs[dirName(m)] = true
	}
	found, err := s.findGarbage(refs)
	if err != nil {
		return nil, err
	}
	if !dryRun && (len(found) > 0 || s.hasPartial()) {
		if err := s.securePartial(); err != nil {
			return nil, err
		}
	}
	seen := map[[2]uint64]bool{}
	for i := range found {
		g := &found[i]
		g.Bytes, err = treeBytes(filepath.Join(s.root, filepath.FromSlash(g.Path)), seen)
		if err != nil {
			g.Err = err
			continue
		}
		g.Err = s.remove(*g, dryRun)
	}
	return found, nil
}

// findGarbage lists the candidates whose <id>@<rev> is not in refs.
func (s *Store) findGarbage(refs map[string]bool) ([]Garbage, error) {
	var out []Garbage
	entries, err := readDirs(s.root)
	if err != nil {
		return nil, err
	}
	for _, name := range entries {
		ref, suffix, ok := splitRef(name)
		if !ok || refs[ref] {
			continue
		}
		switch suffix {
		case "":
			kind := KindModel
			if man, err := readManifest(filepath.Join(s.root, name)); err != nil || dirName(catalog.Model{ID: man.ModelID, Source: catalog.Source{Revision: man.Revision}}) != name {
				kind = KindInvalid
			}
			out = append(out, Garbage{Path: name, Kind: kind, ref: ref})
		case ".hub":
			out = append(out, Garbage{Path: name, Kind: KindHubView, ref: ref})
		}
	}
	if fi, err := os.Lstat(filepath.Join(s.root, partialDir)); err == nil && fi.IsDir() {
		partials, err := readDirs(filepath.Join(s.root, partialDir))
		if err != nil {
			return nil, err
		}
		for _, name := range partials {
			ref, suffix, ok := splitRef(name)
			if !ok {
				continue
			}
			switch {
			case suffix == "" && !refs[ref]: // a referenced one is resumed by the next pull
				out = append(out, Garbage{Path: partialDir + "/" + name, Kind: KindPartialPull, ref: ref})
			case strings.HasPrefix(suffix, ".hub-"): // no pull resumes one, referenced or not
				out = append(out, Garbage{Path: partialDir + "/" + name, Kind: KindPartialHubView, ref: ref})
			}
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list store: %w", err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// readDirs returns the names of the real directories (not links) in dir; a
// missing dir has none.
func readDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list store: %w", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() { // from lstat: a link to a directory is not one
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// splitRef splits a store name into "<id>@<rev>" and what follows the
// revision; ok is false unless the id and revision are valid catalog ones.
func splitRef(name string) (ref, suffix string, ok bool) {
	at := strings.LastIndexByte(name, '@')
	if at < 0 {
		return "", "", false
	}
	id, rest := name[:at], name[at+1:]
	const revLen = 40
	if len(rest) < revLen || !catalog.ValidID(id) || !catalog.ValidRevision(rest[:revLen]) {
		return "", "", false
	}
	return name[:at+1+revLen], rest[revLen:], true
}

// hasPartial reports whether <root>/.partial exists.
func (s *Store) hasPartial() bool {
	_, err := os.Lstat(filepath.Join(s.root, partialDir))
	return err == nil
}

// remove removes g while holding its pull lock. With dryRun it removes
// nothing and reports whether it would, by the same decision: it only does
// not create a missing lock file.
func (s *Store) remove(g Garbage, dryRun bool) error {
	unlock, err := s.lockRef(g.ref, !dryRun)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// No lock file: no pull of it ever ran, since a pull creates it
		// first and it is never removed (a dry run creates none).
	case err != nil:
		return err // ErrPullInProgress, or a lock path that is not a file
	default:
		defer unlock()
	}
	if dryRun {
		return nil
	}
	// RemoveAll removes links, it does not follow them.
	if err := os.RemoveAll(filepath.Join(s.root, filepath.FromSlash(g.Path))); err != nil {
		return fmt.Errorf("remove: %w", err)
	}
	return nil
}

// treeBytes adds up the sizes of the regular files under dir without
// following links, counting each file (device and inode) once across calls
// that share seen.
func treeBytes(dir string, seen map[[2]uint64]bool) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			id := [2]uint64{uint64(st.Dev), st.Ino} //nolint:gosec,unconvert // G115: Dev is uint64 on linux; int32 elsewhere, never negative
			if seen[id] {
				return nil
			}
			seen[id] = true
		}
		n += fi.Size()
		return nil
	})
	return n, err
}
