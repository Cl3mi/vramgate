package store

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // test computes git blob ids
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
)

type openCall struct {
	path   string
	offset int64
}

// fakeHub serves files from memory. Paths in lfs are reported with a SHA-256,
// the rest with a git blob id, as the Hugging Face Hub does.
type fakeHub struct {
	files       map[string][]byte
	lfs         map[string]bool
	corrupt     map[string]bool
	ignoreRange bool
	lists       int
	opens       []openCall
}

func gitBlobID(c []byte) string {
	h := sha1.New() //nolint:gosec // git object ids are SHA-1
	fmt.Fprintf(h, "blob %d\x00", len(c))
	h.Write(c)
	return hex.EncodeToString(h.Sum(nil))
}

func (h *fakeHub) ListFiles(context.Context, string, string) ([]HubFile, error) {
	h.lists++
	var out []HubFile
	for p, c := range h.files {
		f := HubFile{Path: p, Size: int64(len(c))}
		if h.lfs[p] {
			sum := sha256.Sum256(c)
			f.SHA256 = hex.EncodeToString(sum[:])
			if h.corrupt[p] {
				f.SHA256 = strings.Repeat("0", 64)
			}
		} else {
			f.BlobID = gitBlobID(c)
			if h.corrupt[p] {
				f.BlobID = strings.Repeat("0", 40)
			}
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (h *fakeHub) Open(_ context.Context, _, _, p string, offset int64) (io.ReadCloser, int64, error) {
	h.opens = append(h.opens, openCall{p, offset})
	if h.ignoreRange {
		offset = 0
	}
	return io.NopCloser(bytes.NewReader(h.files[p][offset:])), offset, nil
}

var discard = slog.New(slog.DiscardHandler)

func newHub() *fakeHub {
	return &fakeHub{
		files: map[string][]byte{"w.gguf": []byte("GGUF-weights-weights-weights"), "README.md": []byte("readme")},
		lfs:   map[string]bool{"w.gguf": true},
	}
}

func TestPullVerifiesAndFinalizes(t *testing.T) {
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	man, err := s.Pull(context.Background(), hub, m, discard)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(man.Files) != 2 || man.Revision != m.Source.Revision {
		t.Fatalf("manifest = %+v", man)
	}
	for _, f := range man.Files {
		got, err := os.ReadFile(filepath.Join(s.Dir(m), f.Path))
		if err != nil || !bytes.Equal(got, hub.files[f.Path]) {
			t.Fatalf("%s: content %q, err %v", f.Path, got, err)
		}
		sum := sha256.Sum256(got)
		if f.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("%s: manifest sha256 %s is wrong", f.Path, f.SHA256)
		}
	}
	if _, err := os.Stat(s.partial(m)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial dir still exists (err %v)", err)
	}
	if !s.Has(m) {
		t.Fatal("Has = false after Pull")
	}
}

func TestPullIsIdempotent(t *testing.T) {
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	for range 2 {
		if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
			t.Fatalf("Pull: %v", err)
		}
	}
	if hub.lists != 1 {
		t.Fatalf("hub listed %d times, want 1", hub.lists)
	}
}

func TestPullRejectsChecksumMismatch(t *testing.T) {
	for _, path := range []string{"w.gguf", "README.md"} { // LFS and git-blob verification
		t.Run(path, func(t *testing.T) {
			s, m, hub := New(t.TempDir()), testModel(), newHub()
			hub.corrupt = map[string]bool{path: true}
			_, err := s.Pull(context.Background(), hub, m, discard)
			if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("err = %v, want checksum mismatch", err)
			}
			if s.Has(m) {
				t.Fatal("model is in the store after a failed pull")
			}
			if _, err := os.Stat(filepath.Join(s.partial(m), path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("corrupt file kept in partial dir (err %v)", err)
			}
		})
	}
}

func TestPullReplacesInvalidStoreEntry(t *testing.T) {
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	if err := os.MkdirAll(s.Dir(m), 0o755); err != nil { // e.g. left by a crash: no manifest
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(m), "junk"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull over an invalid entry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(m), "junk")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale file survived (err %v)", err)
	}
	if !s.Has(m) {
		t.Fatal("Has = false after Pull")
	}
}

func TestPullRefusesPickleUnlessAllowed(t *testing.T) {
	s, m := New(t.TempDir()), testModel()
	hub := &fakeHub{files: map[string][]byte{"model.pt": []byte("pickle")}}
	if _, err := s.Pull(context.Background(), hub, m, discard); !errors.Is(err, ErrPickleRefused) {
		t.Fatalf("err = %v, want ErrPickleRefused", err)
	}
	m.AllowPickle = true
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull with allow_pickle: %v", err)
	}
}

func TestPullRejectsUnsafePaths(t *testing.T) {
	for _, p := range []string{"../evil.gguf", "./manifest.json", "a//b.gguf", "manifest.json.tmp", "d/manifest.json"} {
		t.Run(p, func(t *testing.T) {
			s, m := New(t.TempDir()), testModel()
			hub := &fakeHub{files: map[string][]byte{p: []byte("x")}}
			_, err := s.Pull(context.Background(), hub, m, discard)
			if err == nil || !strings.Contains(err.Error(), "unsafe") {
				t.Fatalf("err = %v, want unsafe path error", err)
			}
		})
	}
}

type dupHub struct{ *fakeHub }

func (h dupHub) ListFiles(ctx context.Context, r, v string) ([]HubFile, error) {
	fs, err := h.fakeHub.ListFiles(ctx, r, v)
	return append(fs, fs...), err
}

func TestPullRejectsDuplicatePaths(t *testing.T) {
	s, m := New(t.TempDir()), testModel()
	_, err := s.Pull(context.Background(), dupHub{newHub()}, m, discard)
	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("err = %v, want unsafe path error", err)
	}
}

func TestPullRemovesStaleFilesFromPartial(t *testing.T) {
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	m.Source.Include = []string{"w.gguf"}
	if err := os.MkdirAll(filepath.Join(s.partial(m), "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"stale.bin", "sub/stale2.bin"} {
		if err := os.WriteFile(filepath.Join(s.partial(m), f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	for _, f := range []string{"stale.bin", "sub/stale2.bin", "sub"} {
		if _, err := os.Lstat(filepath.Join(s.Dir(m), f)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived finalize (err %v)", f, err)
		}
	}
	if !s.Has(m) {
		t.Fatal("Has = false after Pull")
	}
}

func TestPullRefusesConcurrentPull(t *testing.T) {
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	if err := os.MkdirAll(filepath.Join(s.root, partialDir), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.partial(m)+".lock", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pull(context.Background(), hub, m, discard); !errors.Is(err, ErrPullInProgress) {
		t.Fatalf("err = %v, want ErrPullInProgress", err)
	}
}

func TestPullHonoursInclude(t *testing.T) {
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	m.Source.Include = []string{"*.gguf"}
	man, err := s.Pull(context.Background(), hub, m, discard)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(man.Files) != 1 || man.Files[0].Path != "w.gguf" {
		t.Fatalf("files = %+v, want only w.gguf", man.Files)
	}
	m.Source.Include = []string{"*.safetensors"}
	m.ID = "m2"
	if _, err := s.Pull(context.Background(), hub, m, discard); err == nil {
		t.Fatal("Pull with no matching files succeeded")
	}
}

func TestPullResumesPartialDownload(t *testing.T) {
	for _, ignoreRange := range []bool{false, true} {
		t.Run(fmt.Sprintf("ignoreRange=%v", ignoreRange), func(t *testing.T) {
			s, m, hub := New(t.TempDir()), testModel(), newHub()
			m.Source.Include = []string{"w.gguf"}
			hub.ignoreRange = ignoreRange
			if err := os.MkdirAll(s.partial(m), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(s.partial(m), "w.gguf"), hub.files["w.gguf"][:4], 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
				t.Fatalf("Pull: %v", err)
			}
			if len(hub.opens) != 1 || hub.opens[0].offset != 4 {
				t.Fatalf("opens = %+v, want one open at offset 4", hub.opens)
			}
			got, _ := os.ReadFile(filepath.Join(s.Dir(m), "w.gguf"))
			if !bytes.Equal(got, hub.files["w.gguf"]) {
				t.Fatalf("content = %q", got)
			}
		})
	}
}

// Not parallel: syscall.Umask is process-wide.
func TestPullModesIndependentOfUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	root := filepath.Join(t.TempDir(), "store") // created by the pull, so the root is covered too
	s, m, hub := New(root), testModel(), newHub()
	hub.files["sub/dir/extra.txt"] = []byte("extra")
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	want := map[string]os.FileMode{
		root:                                  0o755,
		filepath.Join(root, partialDir):       0o700,
		s.Dir(m):                              0o755,
		filepath.Join(s.Dir(m), "sub"):        0o755,
		filepath.Join(s.Dir(m), "sub", "dir"): 0o755,
		filepath.Join(s.Dir(m), "w.gguf"):     0o644,
		filepath.Join(s.Dir(m), "sub", "dir", "extra.txt"): 0o644,
		filepath.Join(s.Dir(m), manifestName):              0o644,
	}
	for p, mode := range want {
		fi, err := os.Stat(p)
		if err != nil {
			t.Errorf("%s: %v", p, err)
		} else if fi.Mode().Perm() != mode {
			t.Errorf("%s: mode %o, want %o", p, fi.Mode().Perm(), mode)
		}
	}
}

// TestPullDoesNotFollowALockLink: a link at the lock's path is refused, not
// followed to create or lock a file outside the store.
func TestPullDoesNotFollowALockLink(t *testing.T) {
	s, m, outside := New(t.TempDir()), testModel(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(s.root, partialDir), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "lock")
	if err := os.Symlink(target, s.partial(m)+".lock"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pull(context.Background(), newHub(), m, discard); err == nil {
		t.Fatal("Pull followed the lock's link")
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file was created through the link (err %v)", err)
	}
}

// TestPullSecuresThePartialDir: .partial holds the pull locks, which any user
// who can open one could hold forever, so it is 0700 and its lock files 0600;
// a pull makes an existing .partial it owns 0700.
func TestPullSecuresThePartialDir(t *testing.T) {
	s, m := New(t.TempDir()), testModel()
	dir := filepath.Join(s.root, partialDir)
	if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // G301: the mode of an older store
		t.Fatal(err)
	}
	if _, err := s.Pull(context.Background(), newHub(), m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	for p, want := range map[string]os.FileMode{dir: 0o700, s.partial(m) + ".lock": 0o600} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: mode %v (err %v), want %o", p, fi.Mode().Perm(), err, want)
		}
	}
}

// TestPullBuildsAMissingHubViewUnderTheLock: a pull of a model in the store
// whose hub view is missing builds it only while holding the lock, so it
// never builds into an entry models gc is removing.
func TestPullBuildsAMissingHubViewUnderTheLock(t *testing.T) {
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if err := os.RemoveAll(s.HubDir(m)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.root, partialDir), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.partial(m)+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: fds fit in int
		t.Fatal(err)
	}
	if _, err := s.Pull(context.Background(), hub, m, discard); !errors.Is(err, ErrPullInProgress) {
		t.Fatalf("Pull under a held lock: err %v, want ErrPullInProgress", err)
	}
	if _, err := os.Lstat(s.HubDir(m)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the hub view was built without the lock (err %v)", err)
	}
	_ = f.Close() // releases the lock
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if _, err := os.Stat(s.HubDir(m)); err != nil {
		t.Fatalf("the hub view was not rebuilt: %v", err)
	}
	if hub.lists != 1 {
		t.Fatalf("hub listed %d times, want 1 (the model was in the store)", hub.lists)
	}
}

// TestPullCreatesTheRootsParentsTraversable: only .partial is 0700; the
// directories a pull creates on the way to the root stay traversable by the
// runtime user. Not parallel: syscall.Umask is process-wide.
func TestPullCreatesTheRootsParentsTraversable(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	parent := filepath.Join(t.TempDir(), "data")
	s, m := New(filepath.Join(parent, "models")), testModel()
	if _, err := s.Pull(context.Background(), newHub(), m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if fi, err := os.Stat(parent); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("%s: mode %v (err %v), want 755", parent, fi.Mode().Perm(), err)
	}
}
