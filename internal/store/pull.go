package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
)

// ErrPickleRefused is returned for pickle-format weights, which can execute
// code when loaded, unless the catalog entry sets allow_pickle.
var ErrPickleRefused = errors.New("refusing pickle-format weights (set allow_pickle: true to override)")

// ErrPullInProgress is returned when another pull of the same model, or a
// models gc removing it, holds the lock.
var ErrPullInProgress = errors.New("a pull or gc of this model is already in progress")

// pickleExts are refused before the download. Every other file must match an
// allowed format after it (sniffFormat).
var pickleExts = map[string]bool{".pt": true, ".pth": true, ".pkl": true, ".pickle": true, ".ckpt": true}

// Pull downloads and verifies the files of m into the store. Files land in a
// partial directory first; the model appears in the store only once every file
// is verified, so a failed pull never leaves a usable but incomplete model.
// An interrupted pull resumes where it stopped. Pull holds an exclusive lock
// (flock on <root>/.partial/<id>@<rev>.lock) for its whole duration; a
// concurrent pull of the same model fails with ErrPullInProgress. Files in the
// partial directory that this pull did not select are removed before finalize.
//
// Every pulled model also gets a Hugging Face cache view (HubDir). Pulling a
// model that is already in the store only adds a missing view, under the
// lock. Every write to the store happens under the lock, which models gc
// takes too before it removes an entry of the model.
func (s *Store) Pull(ctx context.Context, hub Hub, m catalog.Model, log *slog.Logger) (Manifest, error) {
	// A model in the store with its view needs no write, so no lock: gc
	// removing it after this check is gc running after the pull returned.
	if man, err := s.Manifest(m); err == nil && s.hasHubView(m) {
		return man, nil
	}
	unlock, err := s.lockPull(m)
	if err != nil {
		return Manifest{}, err
	}
	defer unlock()
	if man, err := s.Manifest(m); err == nil { // in the store, or another pull finished meanwhile
		return man, s.ensureHubView(m, man)
	}
	all, err := hub.ListFiles(ctx, m.Source.Repo, m.Source.Revision)
	if err != nil {
		return Manifest{}, fmt.Errorf("list %s@%s: %w", m.Source.Repo, m.Source.Revision, err)
	}
	files, err := selectFiles(all, m)
	if err != nil {
		return Manifest{}, err
	}
	dir := s.partial(m)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: runtimes read the store as an unprivileged user
		return Manifest{}, fmt.Errorf("create partial dir: %w", err)
	}
	man := Manifest{ModelID: m.ID, Repo: m.Source.Repo, Revision: m.Source.Revision}
	for _, f := range files {
		log.Info("pulling file", "model", m.ID, "file", f.Path, "bytes", f.Size)
		sum, err := fetchFile(ctx, hub, m, dir, f)
		if err != nil {
			return Manifest{}, fmt.Errorf("%s: %w", f.Path, err)
		}
		if !m.AllowPickle {
			ok, err := sniffFormat(filepath.Join(dir, filepath.FromSlash(f.Path)), f.Path)
			if err != nil || !ok {
				// Do not leave untrusted data in the partial directory.
				if rmErr := os.RemoveAll(dir); rmErr != nil {
					log.Warn("remove refused download", "dir", dir, "error", rmErr)
				}
				if err != nil {
					return Manifest{}, fmt.Errorf("%s: %w", f.Path, err)
				}
				return Manifest{}, errFormat(f.Path)
			}
		}
		man.Files = append(man.Files, FileEntry{Path: f.Path, Size: f.Size, SHA256: sum})
	}
	if err := pruneStale(dir, files); err != nil {
		return Manifest{}, fmt.Errorf("remove stale files: %w", err)
	}
	man.PulledAt = time.Now().UTC()
	if err := writeManifest(dir, man); err != nil {
		return Manifest{}, fmt.Errorf("write manifest: %w", err)
	}
	if err := chmodTree(dir); err != nil {
		return Manifest{}, fmt.Errorf("set store modes: %w", err)
	}
	// Manifest(m) failed above, so anything at the final path (left by a crash
	// or a manual copy) holds nothing trustworthy and would block the rename.
	if _, err := os.Stat(s.Dir(m)); err == nil {
		log.Warn("replacing invalid store entry", "model", m.ID, "dir", s.Dir(m))
		if err := os.RemoveAll(s.Dir(m)); err != nil {
			return Manifest{}, fmt.Errorf("remove invalid store entry: %w", err)
		}
	}
	if err := os.Rename(dir, s.Dir(m)); err != nil {
		return Manifest{}, fmt.Errorf("finalize pull: %w", err)
	}
	if err := syncDir(s.root); err != nil {
		return Manifest{}, fmt.Errorf("sync store: %w", err)
	}
	// A view left by an earlier entry may link other files: rebuild it.
	if err := os.RemoveAll(s.HubDir(m)); err != nil {
		return Manifest{}, fmt.Errorf("hub view: %w", err)
	}
	if err := s.buildHubView(m, man); err != nil {
		return Manifest{}, err
	}
	return man, nil
}

// selectFiles applies the include patterns and the safety rules.
func selectFiles(all []HubFile, m catalog.Model) ([]HubFile, error) {
	var out []HubFile
	seen := make(map[string]bool, len(all))
	for _, f := range all {
		if !matchesAny(f.Path, m.Source.Include) {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(f.Path)) || path.Clean(f.Path) != f.Path ||
			strings.HasPrefix(path.Base(f.Path), manifestName) || seen[f.Path] {
			return nil, fmt.Errorf("hub returned unsafe file path %q", f.Path)
		}
		seen[f.Path] = true
		if !m.AllowPickle && pickleExts[strings.ToLower(path.Ext(f.Path))] {
			return nil, fmt.Errorf("%w: %s", ErrPickleRefused, f.Path)
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no file of %s@%s matches the include patterns", m.Source.Repo, m.Source.Revision)
	}
	return out, nil
}

func matchesAny(name string, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok { // patterns are validated by the catalog
			return true
		}
	}
	return false
}

// fetchFile downloads one file into dir, resuming a previous partial download,
// and verifies it. It returns the file's SHA-256.
func fetchFile(ctx context.Context, hub Hub, m catalog.Model, dir string, f HubFile) (string, error) {
	target := filepath.Join(dir, filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil { //nolint:gosec // G301: see Pull
		return "", err
	}
	file, err := os.OpenFile(target, os.O_RDWR|os.O_CREATE, 0o644) //nolint:gosec // G302: runtimes read the store as an unprivileged user
	if err != nil {
		return "", err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	have := info.Size()
	if have > f.Size {
		if err := file.Truncate(0); err != nil {
			return "", err
		}
		have = 0
	}
	h := newFileHasher(f)
	if have > 0 {
		if _, err := io.CopyN(h, file, have); err != nil {
			return "", fmt.Errorf("hash partial file: %w", err)
		}
	}
	if have < f.Size {
		rc, start, err := hub.Open(ctx, m.Source.Repo, m.Source.Revision, f.Path, have)
		if err != nil {
			return "", err
		}
		defer rc.Close()
		if start != have { // the server ignored the range request: start over
			h = newFileHasher(f)
			have = 0
		}
		if err := file.Truncate(have); err != nil {
			return "", err
		}
		if _, err := file.Seek(have, io.SeekStart); err != nil {
			return "", err
		}
		n, err := io.Copy(io.MultiWriter(file, h), io.LimitReader(rc, f.Size-have+1))
		if err != nil {
			return "", fmt.Errorf("download interrupted (re-run pull to resume): %w", err)
		}
		if have+n != f.Size {
			if have+n > f.Size {
				_ = os.Remove(target)
			}
			return "", fmt.Errorf("size mismatch: got %d bytes, want %d", have+n, f.Size)
		}
	}
	if err := file.Sync(); err != nil {
		return "", err
	}
	if err := h.verify(); err != nil {
		_ = os.Remove(target)
		return "", err
	}
	return h.sha256Hex(), nil
}

// chmodTree makes every directory under dir (and dir itself) 0755 and every
// file 0644, whatever the umask. Runtimes read the store as an unprivileged
// user, so a hardened umask must not make the weights unreadable.
func chmodTree(dir string) error {
	return filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, 0o755) //nolint:gosec // G302: world-readable by design, see above
		}
		return os.Chmod(p, 0o644) //nolint:gosec // G302: see above
	})
}

// lockPull takes the exclusive per-model pull lock without blocking.
func (s *Store) lockPull(m catalog.Model) (func(), error) {
	_, statErr := os.Stat(s.root)
	if err := s.securePartial(); err != nil {
		return nil, err
	}
	// The root must be traversable by the runtime user whatever the umask; a
	// pre-existing root is the operator's to configure.
	if errors.Is(statErr, os.ErrNotExist) {
		if err := os.Chmod(s.root, 0o755); err != nil { //nolint:gosec // G302: see chmodTree
			return nil, fmt.Errorf("set store modes: %w", err)
		}
	}
	unlock, err := s.lockRef(dirName(m), true)
	if errors.Is(err, ErrPullInProgress) {
		return nil, fmt.Errorf("%s: %w", m.ID, err)
	}
	return unlock, err
}

// securePartial creates <root>/.partial, and the root, unless they exist,
// and makes a .partial this process owns 0700 whatever its mode was. It
// holds the pull locks: flock needs only a descriptor, so any user who can
// open a lock file could hold that model's lock forever and block its pulls
// and gc. Runtimes never read it: a pull renames its finished entry and hub
// view out of it, and chmodTree makes those 0755.
func (s *Store) securePartial() error {
	if err := os.MkdirAll(s.root, 0o755); err != nil { //nolint:gosec // G301: see Pull
		return fmt.Errorf("create store: %w", err)
	}
	dir := filepath.Join(s.root, partialDir)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create partial dir: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("create partial dir: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm() == 0o700 {
		return nil // another owner's (or not a directory, which locking refuses)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory, owner-only
		return fmt.Errorf("set store modes: %w", err)
	}
	return nil
}

// lockRef takes the pull lock of the store name ref ("<id>@<rev>"),
// <root>/.partial/<ref>.lock, without blocking (flockNB).
func (s *Store) lockRef(ref string, create bool) (func(), error) {
	return flockNB(filepath.Join(s.root, partialDir, ref+".lock"), create)
}

// errLockNotFile refuses a lock path that is not a regular file.
var errLockNotFile = errors.New("not a regular file")

// flockNB takes the exclusive lock on the file at path without blocking,
// creating the file (0600) if create is set. It never follows a link at
// path, and refuses what is not a regular file, alike with and without
// create. ErrPullInProgress means another process holds the lock.
func flockNB(path string, create bool) (func(), error) {
	flags := os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK // O_NONBLOCK: opening a FIFO must not block
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o600) //nolint:gosec // G304: a path in the store
	if errors.Is(err, syscall.EISDIR) {       // O_CREATE on a directory
		err = &fs.PathError{Op: "open", Path: path, Err: errLockNotFile}
	}
	if err != nil {
		return nil, fmt.Errorf("open pull lock: %w", err)
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		if err == nil {
			err = &fs.PathError{Op: "open", Path: path, Err: errLockNotFile}
		}
		return nil, fmt.Errorf("open pull lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // G115: fds fit in int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrPullInProgress
		}
		return nil, fmt.Errorf("lock pull: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:gosec // G115: fds fit in int
		_ = f.Close()
	}, nil
}

// pruneStale removes everything under dir that is not a selected file or an
// ancestor directory of one, so unverified leftovers are never finalized.
func pruneStale(dir string, files []HubFile) error {
	keep := map[string]bool{".": true}
	for _, f := range files {
		for p := filepath.FromSlash(f.Path); p != "."; p = filepath.Dir(p) {
			keep[p] = true
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var walk func(rel string, entries []os.DirEntry) error
	walk = func(rel string, entries []os.DirEntry) error {
		for _, e := range entries {
			r := filepath.Join(rel, e.Name())
			full := filepath.Join(dir, r)
			if !keep[r] {
				if err := os.RemoveAll(full); err != nil {
					return err
				}
				continue
			}
			if e.IsDir() {
				sub, err := os.ReadDir(full)
				if err != nil {
					return err
				}
				if err := walk(r, sub); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(".", entries)
}
