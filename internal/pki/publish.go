package pki

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Files of a published service directory: <certs>/<service>/current is a
// symlink to an immutable version directory .v<unix-nanos> holding these.
const (
	CurrentLink = "current"
	CertFile    = "cert.pem"
	KeyFile     = "key.pem"
	CAFile      = "ca.pem"
)

// Publish writes the leaf of service under certsDir/<service> and switches
// current to it with a symlink rename, so a reader that resolves current
// once sees a matching certificate and key. It keeps the previous version
// (a reader may be inside it) and removes older ones.
//
// Everything is the owner's only (the key 0600, the directories 0700): the
// sidecars run as the orchestrator's uid, and the operators in its group
// (for the admin socket) must not read the keys.
func Publish(certsDir, service string, l *Leaf) error {
	if err := ValidService(service); err != nil {
		return err
	}
	dir := filepath.Join(certsDir, service)
	for _, d := range []string{certsDir, dir} {
		if err := mkdirMode(d, 0o700); err != nil {
			return err
		}
	}
	previous, _ := os.Readlink(filepath.Join(dir, CurrentLink))
	version, err := newVersionDir(dir)
	if err != nil {
		return err
	}
	for _, f := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{{CertFile, l.ChainPEM, 0o644}, {KeyFile, l.KeyPEM, 0o600}, {CAFile, l.RootPEM, 0o644}} {
		if err := writeNew(filepath.Join(dir, version, f.name), f.data, f.mode); err != nil {
			return fmt.Errorf("publish %s: %w", service, err)
		}
		if err := os.Chmod(filepath.Join(dir, version, f.name), f.mode); err != nil {
			return fmt.Errorf("publish %s: %w", service, err)
		}
	}
	tmp := filepath.Join(dir, CurrentLink+".tmp-"+version)
	if err := os.Symlink(version, tmp); err != nil {
		return fmt.Errorf("publish %s: %w", service, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, CurrentLink)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("publish %s: %w", service, err)
	}
	return prune(dir, version, previous)
}

// newVersionDir creates a fresh .v<unix-nanos> directory in dir.
func newVersionDir(dir string) (string, error) {
	n := time.Now().UnixNano()
	for range 100 {
		name := ".v" + strconv.FormatInt(n, 10)
		err := os.Mkdir(filepath.Join(dir, name), 0o700)
		if err == nil {
			return name, os.Chmod(filepath.Join(dir, name), 0o700) //nolint:gosec // G302: a directory needs x; owner only
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("version dir: %w", err)
		}
		n++
	}
	return "", fmt.Errorf("version dir: no free name in %s", dir)
}

// prune removes version directories other than keep, and stale temporary
// links of interrupted publishes.
func prune(dir string, keep ...string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("prune %s: %w", dir, err)
	}
	var errs []error
	for _, e := range entries {
		name := e.Name()
		stale := strings.HasPrefix(name, ".v") && !slices.Contains(keep, name) || strings.HasPrefix(name, CurrentLink+".tmp-")
		if stale {
			if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// mkdirMode creates dir if needed and sets its mode (MkdirAll is subject
// to the umask).
func mkdirMode(dir string, mode os.FileMode) error {
	if err := os.MkdirAll(dir, mode); err != nil {
		return err
	}
	return os.Chmod(dir, mode)
}

// LoadDir reads the material published in a service directory.
func LoadDir(dir string) (*Material, error) {
	m, _, err := loadDir(dir)
	return m, err
}

// loadDir resolves current once and reads the three files from the version
// it points at; it also returns that version's name.
func loadDir(dir string) (*Material, string, error) {
	target, err := os.Readlink(filepath.Join(dir, CurrentLink))
	if err != nil {
		return nil, "", fmt.Errorf("certificate directory: %w", err)
	}
	if filepath.IsAbs(target) || strings.Contains(target, "/") {
		return nil, "", fmt.Errorf("certificate directory %s: current points outside it (%q)", dir, target)
	}
	var data [3][]byte
	for i, name := range []string{CertFile, KeyFile, CAFile} {
		if data[i], err = os.ReadFile(filepath.Join(dir, target, name)); err != nil {
			return nil, "", fmt.Errorf("certificate directory: %w", err)
		}
	}
	m, err := NewMaterial(data[0], data[1], data[2])
	if err != nil {
		return nil, "", fmt.Errorf("certificate directory %s/%s: %w", dir, target, err)
	}
	return m, target, nil
}
