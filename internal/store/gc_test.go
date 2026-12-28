package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/Cl3mi/vramgate/internal/catalog"
)

func model(id, rev string) catalog.Model {
	return catalog.Model{ID: id, Source: catalog.Source{Repo: "org/" + id, Revision: strings.Repeat(rev, 40)}}
}

// pulled pulls each model into s with the fake hub.
func pulled(t *testing.T, s *Store, ms ...catalog.Model) {
	t.Helper()
	for _, m := range ms {
		if _, err := s.Pull(context.Background(), newHub(), m, discard); err != nil {
			t.Fatalf("pull %s: %v", m.ID, err)
		}
	}
}

func exists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// summary is "<path> <kind>" per entry, and the error if there is one.
func summary(gs []Garbage) []string {
	var out []string
	for _, g := range gs {
		s := g.Path + " " + g.Kind
		if g.Err != nil {
			s += ": " + g.Err.Error()
		}
		out = append(out, s)
	}
	return out
}

func TestGCRemovesWhatNoCatalogModelReferences(t *testing.T) {
	s := New(t.TempDir())
	keep, oldRev, gone := model("m1", "a"), model("m1", "c"), model("m2", "b")
	pulled(t, s, keep, oldRev, gone)

	got, err := s.GC([]catalog.Model{keep}, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"m1@" + oldRev.Source.Revision + " model",
		"m1@" + oldRev.Source.Revision + ".hub hub view",
		"m2@" + gone.Source.Revision + " model",
		"m2@" + gone.Source.Revision + ".hub hub view",
	}
	if !slices.Equal(summary(got), want) {
		t.Fatalf("GC = %q, want %q", summary(got), want)
	}
	for _, m := range []catalog.Model{oldRev, gone} {
		if exists(t, s.Dir(m)) || exists(t, s.HubDir(m)) {
			t.Errorf("%s@%s is still in the store", m.ID, m.Source.Revision)
		}
	}
	if !s.Has(keep) || !exists(t, s.HubDir(keep)) {
		t.Fatal("GC removed the model the catalog references, or its hub view")
	}
	// Nothing is left to remove.
	if again, err := s.GC([]catalog.Model{keep}, false); err != nil || len(again) != 0 {
		t.Fatalf("second GC = %q, %v", summary(again), err)
	}
}

func TestGCDryRunRemovesNothing(t *testing.T) {
	s := New(t.TempDir())
	keep, gone := model("m1", "a"), model("m2", "b")
	pulled(t, s, keep, gone)
	got, err := s.GC([]catalog.Model{keep}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Bytes <= 0 {
		t.Fatalf("dry run = %+v, want m2's entry (with its size) and hub view", got)
	}
	if !s.Has(gone) || !exists(t, s.HubDir(gone)) {
		t.Fatal("a dry run removed something")
	}
}

// TestGCCountsHardLinksOnce: a hub view's files are hard links to its
// entry's, so removing both frees the entry's size, plus the view's refs.
func TestGCCountsHardLinksOnce(t *testing.T) {
	s := New(t.TempDir())
	gone := model("m2", "b")
	pulled(t, s, gone)
	var entry int64
	err := filepath.WalkDir(s.Dir(gone), func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		fi, err := d.Info()
		entry += fi.Size()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GC(nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Bytes != entry || got[1].Bytes != int64(len(gone.Source.Revision)) {
		t.Fatalf("GC = %+v, want the entry with %d bytes, the view with only refs/main (%d)", got, entry, len(gone.Source.Revision))
	}
}

func TestGCPartials(t *testing.T) {
	s := New(t.TempDir())
	keep, gone, busy := model("m1", "a"), model("m2", "b"), model("m3", "d")
	for _, m := range []catalog.Model{keep, gone, busy} {
		if err := os.MkdirAll(filepath.Join(s.partial(m), "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.partial(m), "sub", "w.gguf"), []byte("GGUF-half"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A hub view left half-built by a crash, of a model the catalog dropped.
	hubTmp := filepath.Join(s.root, partialDir, dirName(gone)+".hub-12345")
	if err := os.MkdirAll(hubTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	// A pull of busy is running: it holds the lock.
	lock, err := os.OpenFile(s.partial(busy)+".lock", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: fds fit in int
		t.Fatal(err)
	}

	for _, dryRun := range []bool{true, false} {
		got, err := s.GC([]catalog.Model{keep}, dryRun)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			".partial/" + dirName(gone) + " partial pull",
			".partial/" + dirName(gone) + ".hub-12345 partial hub view",
			".partial/" + dirName(busy) + " partial pull: " + ErrPullInProgress.Error(),
		}
		if !slices.Equal(summary(got), want) {
			t.Fatalf("GC(dryRun=%v) = %q, want %q", dryRun, summary(got), want)
		}
		if !errors.Is(got[2].Err, ErrPullInProgress) {
			t.Fatalf("busy partial: err %v, want ErrPullInProgress", got[2].Err)
		}
	}
	if exists(t, s.partial(gone)) || exists(t, hubTmp) {
		t.Error("the unreferenced partial pull or hub view is still there")
	}
	if !exists(t, filepath.Join(s.partial(keep), "sub", "w.gguf")) {
		t.Error("GC removed the interrupted pull of a catalog model (pull resumes it)")
	}
	if !exists(t, filepath.Join(s.partial(busy), "sub", "w.gguf")) {
		t.Error("GC removed a partial pull while its pull held the lock")
	}
}

// TestGCLeavesWhatIsNotTheStoresOwn: only real directories named as the
// store names them are candidates; symbolic links are never followed.
func TestGCLeavesWhatIsNotTheStoresOwn(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	s := New(root)
	target := filepath.Join(outside, "precious")
	if err := os.WriteFile(target, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	rev := strings.Repeat("e", 40)
	dirs := []string{"lost+found", "notes", "m4@not-a-revision", "Upper@" + rev, "m4@" + rev + ".bak", partialDir + "/stray"}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "m5@"+rev), []byte("a file, not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"m6@" + rev:                         outside, // an entry that is a link out of the store
		"m6@" + rev + ".hub":                outside,
		partialDir + "/m6@" + rev:           outside,
		partialDir + "/m6@" + rev + ".lock": target,
	}
	for name, to := range links {
		if err := os.Symlink(to, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	// An unreferenced entry without a manifest (a crash, a manual copy),
	// holding a link out of the store: the entry goes, the link's target
	// stays.
	invalid := filepath.Join(root, "m7@"+rev)
	if err := os.MkdirAll(invalid, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(invalid, "escape")); err != nil {
		t.Fatal(err)
	}

	got, err := s.GC(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"m7@" + rev + " invalid"}; !slices.Equal(summary(got), want) {
		t.Fatalf("GC = %q, want %q", summary(got), want)
	}
	if exists(t, invalid) {
		t.Error("the invalid entry is still there")
	}
	for _, d := range dirs {
		if !exists(t, filepath.Join(root, d)) {
			t.Errorf("GC removed %s, which is not the store's", d)
		}
	}
	for name := range links {
		if !exists(t, filepath.Join(root, name)) {
			t.Errorf("GC removed the link %s", name)
		}
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep me" {
		t.Fatalf("the file outside the store: %q, %v", data, err)
	}
}

func TestGCEmptyOrMissingStore(t *testing.T) {
	for _, root := range []string{t.TempDir(), filepath.Join(t.TempDir(), "none")} {
		got, err := New(root).GC(nil, false)
		if err != nil || len(got) != 0 {
			t.Errorf("GC of %s = %q, %v; want nothing", root, summary(got), err)
		}
	}
}

// TestGCDoesNotFollowALockLink: the lock of a partial pull is opened without
// following a link, so GC neither creates nor locks a file outside the store.
func TestGCDoesNotFollowALockLink(t *testing.T) {
	s, outside := New(t.TempDir()), t.TempDir()
	gone := model("m8", "f")
	if err := os.MkdirAll(s.partial(gone), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "created-through-the-link")
	if err := os.Symlink(target, s.partial(gone)+".lock"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GC(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Kind != "partial pull" || got[0].Err == nil {
		t.Fatalf("GC = %q, want the partial pull, not removed", summary(got))
	}
	if !exists(t, s.partial(gone)) || exists(t, target) {
		t.Fatal("GC removed the partial pull, or created a file through the lock's link")
	}
}

// holdLock takes m's pull lock as a running pull would, until the test ends.
func holdLock(t *testing.T, s *Store, m catalog.Model) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(s.root, partialDir), 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(s.partial(m)+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: fds fit in int
		t.Fatal(err)
	}
}

// TestGCKeepsEveryEntryUnderAHeldLock: a pull holds its lock through the
// rename into <id>@<rev>/ and the hub view's build, so GC removes no entry
// of a model, of any kind, while its lock is held.
func TestGCKeepsEveryEntryUnderAHeldLock(t *testing.T) {
	s := New(t.TempDir())
	busy, invalid := model("m2", "b"), model("m3", "c")
	pulled(t, s, busy)
	for _, d := range []string{s.partial(busy), s.partial(busy) + ".hub-1", s.Dir(invalid)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	holdLock(t, s, busy)
	holdLock(t, s, invalid)
	for _, dryRun := range []bool{true, false} {
		got, err := s.GC(nil, dryRun)
		if err != nil {
			t.Fatal(err)
		}
		busyErr := ": " + ErrPullInProgress.Error()
		want := []string{
			".partial/" + dirName(busy) + " partial pull" + busyErr,
			".partial/" + dirName(busy) + ".hub-1 partial hub view" + busyErr,
			dirName(busy) + " model" + busyErr,
			dirName(busy) + ".hub hub view" + busyErr,
			dirName(invalid) + " invalid" + busyErr,
		}
		if !slices.Equal(summary(got), want) {
			t.Fatalf("GC(dryRun=%v) = %q, want %q", dryRun, summary(got), want)
		}
		for _, g := range got {
			if !errors.Is(g.Err, ErrPullInProgress) {
				t.Fatalf("%s: err %v, want ErrPullInProgress", g.Path, g.Err)
			}
			if !exists(t, filepath.Join(s.root, g.Path)) {
				t.Fatalf("GC(dryRun=%v) removed %s under its pull lock", dryRun, g.Path)
			}
		}
	}
	if !s.Has(busy) {
		t.Fatal("the model under its pull lock lost its manifest")
	}
}

// TestGCRemovesAStaleHubViewBuildOfAReferencedModel: a hub view's build
// directory outlives only a crash, and no pull resumes it, so GC removes it
// even for a catalog model, unless a pull of that model holds the lock.
func TestGCRemovesAStaleHubViewBuildOfAReferencedModel(t *testing.T) {
	s := New(t.TempDir())
	keep, busy := model("m1", "a"), model("m2", "b")
	pulled(t, s, keep, busy)
	stale, building := s.partial(keep)+".hub-1", s.partial(busy)+".hub-2"
	for _, d := range []string{stale, building} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	holdLock(t, s, busy)
	got, err := s.GC([]catalog.Model{keep, busy}, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		".partial/" + dirName(keep) + ".hub-1 partial hub view",
		".partial/" + dirName(busy) + ".hub-2 partial hub view: " + ErrPullInProgress.Error(),
	}
	if !slices.Equal(summary(got), want) {
		t.Fatalf("GC = %q, want %q", summary(got), want)
	}
	if exists(t, stale) || !exists(t, building) {
		t.Fatal("GC kept the stale build, or removed the one a pull holds the lock of")
	}
	if !s.Has(keep) || !exists(t, s.HubDir(keep)) {
		t.Fatal("GC removed the referenced model or its hub view")
	}
}

// TestGCDryRunDecidesAsTheRealRun: a lock path that is not a regular file
// (a directory, a FIFO) is refused alike by a dry run and a real one, and
// opening a FIFO does not block.
func TestGCDryRunDecidesAsTheRealRun(t *testing.T) {
	for name, mk := range map[string]func(string) error{
		"directory": func(p string) error { return os.Mkdir(p, 0o700) },
		"fifo":      func(p string) error { return syscall.Mkfifo(p, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			s := New(t.TempDir())
			gone := model("m2", "b")
			pulled(t, s, gone)
			lock := s.partial(gone) + ".lock"
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			if err := mk(lock); err != nil {
				t.Fatal(err)
			}
			var runs [2][]string
			for i, dryRun := range []bool{true, false} {
				got, err := s.GC(nil, dryRun)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != 2 || got[0].Err == nil || got[1].Err == nil {
					t.Fatalf("GC(dryRun=%v) = %q, want both entries kept", dryRun, summary(got))
				}
				runs[i] = summary(got)
			}
			if !slices.Equal(runs[0], runs[1]) {
				t.Fatalf("dry run %q, real run %q", runs[0], runs[1])
			}
			if !s.Has(gone) {
				t.Fatal("GC removed the entry")
			}
		})
	}
}

// TestGCSecuresThePartialDir: any user who can open a lock file can hold its
// lock forever, so a real GC makes an existing .partial it owns 0700; a dry
// run changes nothing.
func TestGCSecuresThePartialDir(t *testing.T) {
	s := New(t.TempDir())
	gone := model("m2", "b")
	pulled(t, s, gone)
	dir := filepath.Join(s.root, partialDir)
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: the mode of an older store
		t.Fatal(err)
	}
	for _, c := range []struct {
		dryRun bool
		want   os.FileMode
	}{{true, 0o755}, {false, 0o700}} {
		if _, err := s.GC([]catalog.Model{gone}, c.dryRun); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != c.want {
			t.Fatalf("GC(dryRun=%v): .partial mode %v (err %v), want %o", c.dryRun, fi.Mode().Perm(), err, c.want)
		}
	}
}
