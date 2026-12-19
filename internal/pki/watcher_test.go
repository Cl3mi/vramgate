package pki

import (
	"context"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var discard = slog.New(slog.DiscardHandler)

// publishNew issues a leaf for service at now and publishes it.
func publishNew(t *testing.T, ca *CA, certs, service string, ttl time.Duration, now time.Time) *Leaf {
	t.Helper()
	l, err := ca.Issue(service, ttl, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := Publish(certs, service, l); err != nil {
		t.Fatal(err)
	}
	return l
}

// fakeClock is a settable Clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

func serialOf(w *Watcher) *big.Int { return w.Material().Cert.Leaf.SerialNumber }

func TestWatcherReloadsAndKeepsLastGood(t *testing.T) {
	ca, _ := newTestCA(t)
	certs := t.TempDir()
	first := publishNew(t, ca, certs, "caddy", time.Hour, t0)
	clock := &fakeClock{t: t0}
	w, err := NewWatcher(filepath.Join(certs, "caddy"), discard, clock.now)
	if err != nil {
		t.Fatal(err)
	}
	if serialOf(w).Cmp(first.Cert.SerialNumber) != 0 || w.Material().Identity != "caddy" {
		t.Fatalf("loaded serial %v identity %q", serialOf(w), w.Material().Identity)
	}
	if err := w.Reload(); err != nil {
		t.Fatalf("reload without change: %v", err)
	}
	second := publishNew(t, ca, certs, "caddy", time.Hour, t0)
	if err := w.Reload(); err != nil || serialOf(w).Cmp(second.Cert.SerialNumber) != 0 {
		t.Fatalf("after publish: serial %v, %v; want %v", serialOf(w), err, second.Cert.SerialNumber)
	}

	// A broken version keeps the last good material.
	dir := filepath.Join(certs, "caddy")
	if err := os.Mkdir(filepath.Join(dir, ".vbroken"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{CertFile, KeyFile, CAFile} {
		if err := os.WriteFile(filepath.Join(dir, ".vbroken", f), []byte("garbage"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	swapLink(t, dir, ".vbroken")
	if err := w.Reload(); err == nil {
		t.Fatal("broken material reloaded without error")
	}
	if serialOf(w).Cmp(second.Cert.SerialNumber) != 0 {
		t.Fatal("broken reload replaced the last good material")
	}

	// Another service's material in this directory is refused.
	other := publishNew(t, ca, certs, "litellm", time.Hour, t0)
	_ = other
	if err := os.Symlink(filepath.Join("..", "litellm", mustReadlink(t, filepath.Join(certs, "litellm"))), filepath.Join(dir, ".vother")); err != nil {
		t.Fatal(err)
	}
	swapLink(t, dir, ".vother")
	if err := w.Reload(); err == nil || serialOf(w).Cmp(second.Cert.SerialNumber) != 0 {
		t.Fatalf("identity change accepted: %v", err)
	}
}

func swapLink(t *testing.T, dir, target string) {
	t.Helper()
	tmp := filepath.Join(dir, "link.tmp")
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, CurrentLink)); err != nil {
		t.Fatal(err)
	}
}

func mustReadlink(t *testing.T, dir string) string {
	t.Helper()
	target, err := os.Readlink(filepath.Join(dir, CurrentLink))
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func TestWatcherNeedsMaterialAtStart(t *testing.T) {
	if _, err := NewWatcher(t.TempDir(), discard, nil); err == nil {
		t.Fatal("watcher started without material")
	}
}

// TestWatcherReloadsNearExpiry: a handshake that finds the cached leaf
// within a minute of expiry reloads at once instead of waiting for the poll,
// at most once per second.
func TestWatcherReloadsNearExpiry(t *testing.T) {
	ca, _ := newTestCA(t)
	certs := t.TempDir()
	first := publishNew(t, ca, certs, "caddy", time.Hour, t0)
	clock := &fakeClock{t: t0}
	w, err := NewWatcher(filepath.Join(certs, "caddy"), discard, clock.now)
	if err != nil {
		t.Fatal(err)
	}
	second := publishNew(t, ca, certs, "caddy", time.Hour, t0.Add(30*time.Minute))
	if serialOf(w).Cmp(first.Cert.SerialNumber) != 0 {
		t.Fatal("reloaded long before expiry")
	}
	clock.set(first.Cert.NotAfter.Add(-30 * time.Second))
	if serialOf(w).Cmp(second.Cert.SerialNumber) != 0 {
		t.Fatal("no reload within a minute of expiry")
	}
	third := publishNew(t, ca, certs, "caddy", time.Hour, t0.Add(31*time.Minute))
	clock.set(second.Cert.NotAfter.Add(-30 * time.Second))
	if serialOf(w).Cmp(third.Cert.SerialNumber) != 0 {
		t.Fatal("no reload near the second expiry")
	}
	fourth := publishNew(t, ca, certs, "caddy", time.Hour, t0.Add(32*time.Minute))
	clock.set(second.Cert.NotAfter.Add(-29500 * time.Millisecond))
	if serialOf(w).Cmp(fourth.Cert.SerialNumber) == 0 {
		t.Fatal("reload attempts are not throttled")
	}
}

func TestWatcherRunPolls(t *testing.T) {
	ca, _ := newTestCA(t)
	certs := t.TempDir()
	publishNew(t, ca, certs, "caddy", time.Hour, t0)
	w, err := NewWatcher(filepath.Join(certs, "caddy"), discard, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx, 10*time.Millisecond); close(done) }()
	defer func() { cancel(); <-done }()
	next := publishNew(t, ca, certs, "caddy", time.Hour, t0)
	deadline := time.Now().Add(5 * time.Second)
	for serialOf(w).Cmp(next.Cert.SerialNumber) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("poll did not pick up the new material")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// writeVersion writes a version directory by hand and points current at it.
func writeVersion(t *testing.T, dir, name string, chain, key, root []byte) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, name), 0o750); err != nil {
		t.Fatal(err)
	}
	for f, data := range map[string][]byte{CertFile: chain, KeyFile: key, CAFile: root} {
		if err := os.WriteFile(filepath.Join(dir, name, f), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	swapLink(t, dir, name)
}

// TestWatcherValidatesNewMaterial: a new version is swapped in only if its
// key matches, its chain verifies to its own CA file and it is valid now;
// otherwise the last good material stays.
func TestWatcherValidatesNewMaterial(t *testing.T) {
	ca, _ := newTestCA(t)
	foreign, _ := newTestCA(t)
	certs := t.TempDir()
	good := publishNew(t, ca, certs, "caddy", time.Hour, t0)
	dir := filepath.Join(certs, "caddy")
	w, err := NewWatcher(dir, discard, func() time.Time { return t0.Add(time.Minute) })
	if err != nil {
		t.Fatal(err)
	}
	issue := func(ca *CA, at time.Time) *Leaf {
		l, err := ca.Issue("caddy", time.Hour, at)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	expired, early := issue(ca, t0.Add(-2*time.Hour)), issue(ca, t0.Add(time.Hour))
	other, alien := issue(ca, t0), issue(foreign, t0)
	for name, files := range map[string][3][]byte{
		"expired":           {expired.ChainPEM, expired.KeyPEM, expired.RootPEM},
		"not yet valid":     {early.ChainPEM, early.KeyPEM, early.RootPEM},
		"key of another":    {other.ChainPEM, good.KeyPEM, other.RootPEM},
		"foreign chain":     {alien.ChainPEM, alien.KeyPEM, good.RootPEM},
		"chain of other CA": {append(certPEM(alien.Cert), certPEM(ca.Intermediate)...), alien.KeyPEM, good.RootPEM},
	} {
		t.Run(name, func(t *testing.T) {
			writeVersion(t, dir, ".v"+strings.ReplaceAll(name, " ", "-"), files[0], files[1], files[2])
			if err := w.Reload(); err == nil {
				t.Fatal("invalid material reloaded without error")
			}
			if serialOf(w).Cmp(good.Cert.SerialNumber) != 0 {
				t.Fatal("invalid material replaced the last good one")
			}
		})
	}
}
