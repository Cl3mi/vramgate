package pki

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublishLayout(t *testing.T) {
	ca, _ := newTestCA(t)
	certs := filepath.Join(t.TempDir(), "certs")
	var targets []string
	for i := range 3 {
		l, err := ca.Issue("caddy", time.Hour, t0.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := Publish(certs, "caddy", l); err != nil {
			t.Fatal(err)
		}
		target, err := os.Readlink(filepath.Join(certs, "caddy", CurrentLink))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(target, ".v") || strings.Contains(target, "/") {
			t.Fatalf("current -> %q, want a relative .v<n> directory", target)
		}
		targets = append(targets, target)
		m, err := LoadDir(filepath.Join(certs, "caddy"))
		if err != nil {
			t.Fatal(err)
		}
		if m.Cert.Leaf.SerialNumber.Cmp(l.Cert.SerialNumber) != 0 {
			t.Fatalf("publish %d: current holds serial %v, want %v", i, m.Cert.Leaf.SerialNumber, l.Cert.SerialNumber)
		}
	}
	entries, err := os.ReadDir(filepath.Join(certs, "caddy"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	// The current version, the previous one (a reader may still be in it)
	// and the link; the first version is gone.
	if len(names) != 3 || !slices.Contains(names, targets[1]) || !slices.Contains(names, targets[2]) || !slices.Contains(names, CurrentLink) {
		t.Fatalf("service dir holds %v, want current, %s and %s", names, targets[1], targets[2])
	}
	// Owner only: the sidecars read as the orchestrator's uid, and the
	// operators in its group (for the admin socket) must not read the keys.
	for name, mode := range map[string]os.FileMode{CertFile: 0o644, KeyFile: 0o600, CAFile: 0o644} {
		fi, err := os.Stat(filepath.Join(certs, "caddy", CurrentLink, name))
		if err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, mode %v; want %v", name, err, fi.Mode().Perm(), mode)
		}
	}
	for _, d := range []string{certs, filepath.Join(certs, "caddy"), filepath.Join(certs, "caddy", targets[2])} {
		if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, mode %v; want 0700", d, err, fi.Mode().Perm())
		}
	}
	if err := Publish(certs, "../x", nil); err == nil {
		t.Fatal("published under an invalid service name")
	}
}

// TestPublishReadersNeverSeeMismatch races readers against rapid
// publishing: every load either matches cert and key or (rarely, when two
// swaps overtake a reader) finds its version gone; never a mismatch.
func TestPublishReadersNeverSeeMismatch(t *testing.T) {
	ca, _ := newTestCA(t)
	certs := t.TempDir()
	var leaves []*Leaf
	for i := range 4 {
		l, err := ca.Issue("litellm", time.Hour, t0.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		leaves = append(leaves, l)
	}
	if err := Publish(certs, "litellm", leaves[0]); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var loads, gone atomic.Int64
	var wg sync.WaitGroup
	errc := make(chan error, 8)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				_, err := LoadDir(filepath.Join(certs, "litellm"))
				switch {
				case err == nil:
					loads.Add(1)
				case errors.Is(err, fs.ErrNotExist):
					gone.Add(1)
				default:
					errc <- err
					return
				}
			}
		}()
	}
	for i := range 200 {
		if err := Publish(certs, "litellm", leaves[i%len(leaves)]); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Fatalf("reader saw inconsistent material: %v", err)
	}
	if loads.Load() == 0 {
		t.Fatal("no successful load")
	}
	t.Logf("%d loads, %d found their version removed", loads.Load(), gone.Load())
}
