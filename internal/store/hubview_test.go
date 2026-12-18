package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPullBuildsHubView(t *testing.T) {
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	hub.files["sub/extra.txt"] = []byte("extra")
	man, err := s.Pull(context.Background(), hub, m, discard)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	repo := filepath.Join(s.HubDir(m), "models--org--m1")
	ref, err := os.ReadFile(filepath.Join(repo, "refs", "main"))
	if err != nil || string(ref) != m.Source.Revision {
		t.Fatalf("refs/main = %q, %v; want the revision", ref, err)
	}
	for _, f := range man.Files {
		orig, err := os.Stat(filepath.Join(s.Dir(m), filepath.FromSlash(f.Path)))
		if err != nil {
			t.Fatal(err)
		}
		view, err := os.Stat(filepath.Join(repo, "snapshots", m.Source.Revision, filepath.FromSlash(f.Path)))
		if err != nil {
			t.Fatalf("%s missing from the view: %v", f.Path, err)
		}
		if !os.SameFile(orig, view) {
			t.Errorf("%s in the view is a copy, want a hard link", f.Path)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "snapshots", m.Source.Revision, manifestName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("manifest is in the view (err %v)", err)
	}
	list, err := s.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %+v, %v; the view must not count as a model", list, err)
	}
	if HubViewDir(s.Dir(m)) != s.HubDir(m) || HubRepoDir("org/m1") != "models--org--m1" {
		t.Fatalf("HubViewDir = %q, HubRepoDir = %q", HubViewDir(s.Dir(m)), HubRepoDir("org/m1"))
	}
}

func TestPullAddsMissingHubViewWithoutDownloading(t *testing.T) {
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if err := os.RemoveAll(s.HubDir(m)); err != nil { // a model pulled before the view existed
		t.Fatal(err)
	}
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("second Pull: %v", err)
	}
	if hub.lists != 1 || len(hub.opens) != 2 {
		t.Fatalf("hub listed %d times, opened %d files; want no new download", hub.lists, len(hub.opens))
	}
	if _, err := os.Stat(filepath.Join(s.HubDir(m), "models--org--m1", "snapshots", m.Source.Revision, "w.gguf")); err != nil {
		t.Fatalf("view not rebuilt: %v", err)
	}
}

// Not parallel: syscall.Umask is process-wide.
func TestHubViewModesIndependentOfUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	s, m, hub := New(t.TempDir()), testModel(), newHub()
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	err := filepath.WalkDir(s.HubDir(m), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		want := os.FileMode(0o644)
		if d.IsDir() {
			want = 0o755
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s: mode %o, want %o", p, fi.Mode().Perm(), want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
