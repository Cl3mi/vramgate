package state

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadMissingIsEmpty(t *testing.T) {
	f, err := Load(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(f.Modes) != 0 || len(f.Aliases) != 0 || len(f.LearnedMiB) != 0 || f.Modes == nil {
		t.Fatalf("Load = %+v, want empty non-nil maps", f)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.json")
	want := File{
		Modes:      map[string]Mode{"a": Pinned, "b": Disabled},
		Aliases:    map[string]string{"chat": "a"},
		LearnedMiB: map[string]int{LearnedKey("a", "rev"): 900},
	}
	if err := Save(path, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want.Version = version
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Load = %+v, want %+v", got, want)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("state dir has %d entries, want only state.json (no temp files)", len(entries))
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestLoadRejectsBadFiles(t *testing.T) {
	for name, content := range map[string]string{
		"garbage":      "{",
		"version":      `{"version": 2}`,
		"unknown mode": `{"version": 1, "modes": {"a": "sometimes"}}`,
	} {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "state") {
			t.Errorf("%s: err = %v, want a state error", name, err)
		}
	}
}
