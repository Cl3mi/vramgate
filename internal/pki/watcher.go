package pki

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// nearExpiry is how close to its expiry a cached leaf makes a handshake
// try a reload at once instead of waiting for the next poll.
const nearExpiry = time.Minute

// reloadThrottle spaces out the handshake-triggered reload attempts.
const reloadThrottle = time.Second

// Watcher serves the material published in one service directory and
// follows its rotation by polling (stdlib only; the poll is far shorter than
// the renewal margin). A new version replaces the current material only if
// it verifies (key, chain to its CA file, validity now); otherwise the last
// good material stays.
type Watcher struct {
	dir string
	log *slog.Logger
	now Clock

	cur     atomic.Pointer[Material]
	lastTry atomic.Int64 // unix nanos of the last handshake-triggered reload

	mu     sync.Mutex // serialises reloads; guards target
	target string     // the version directory cur came from
}

// NewWatcher loads the material in dir (a service directory with current/)
// and fails if there is none: a consumer must not start without it.
func NewWatcher(dir string, log *slog.Logger, now Clock) (*Watcher, error) {
	m, target, err := loadDir(dir)
	if err != nil {
		return nil, err
	}
	w := &Watcher{dir: dir, log: log, now: now, target: target}
	w.cur.Store(m)
	w.logLoaded(m)
	return w, nil
}

// Material returns the current material. Near the leaf's expiry it first
// tries a reload, so a handshake never waits for the poll to catch up.
func (w *Watcher) Material() *Material {
	m := w.cur.Load()
	now := w.now.now()
	if now.Before(m.NotAfter.Add(-nearExpiry)) {
		return m
	}
	last := w.lastTry.Load()
	if now.UnixNano()-last < int64(reloadThrottle) || !w.lastTry.CompareAndSwap(last, now.UnixNano()) {
		return m
	}
	if w.mu.TryLock() {
		_ = w.reloadLocked()
		w.mu.Unlock()
	}
	return w.cur.Load()
}

// Reload re-reads the directory if current points at a new version.
func (w *Watcher) Reload() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reloadLocked()
}

func (w *Watcher) reloadLocked() error {
	target, err := os.Readlink(filepath.Join(w.dir, CurrentLink))
	if err == nil && target == w.target {
		return nil
	}
	m, target, err := loadDir(w.dir)
	switch {
	case err != nil:
	case m.Identity != w.cur.Load().Identity:
		err = fmt.Errorf("certificate directory %s: identity changed from %q to %q", w.dir, w.cur.Load().Identity, m.Identity)
	default:
		if verr := m.Verify(w.now.now()); verr != nil {
			err = fmt.Errorf("certificate directory %s/%s: %w", w.dir, target, verr)
		}
	}
	if err != nil {
		w.log.Warn("mtls_reload_failed", "dir", w.dir, "err", err.Error(), "keeping_not_after", w.cur.Load().NotAfter)
		return err
	}
	w.target = target
	w.cur.Store(m)
	w.logLoaded(m)
	return nil
}

func (w *Watcher) logLoaded(m *Material) {
	w.log.Info("mtls_certificate_loaded", "dir", w.dir, "identity", m.Identity,
		"serial", m.Cert.Leaf.SerialNumber.String(), "not_after", m.NotAfter)
}

// Run reloads every poll until ctx ends.
func (w *Watcher) Run(ctx context.Context, poll time.Duration) {
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = w.Reload()
		}
	}
}
