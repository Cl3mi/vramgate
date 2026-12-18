package store

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// pickleProto2 is pickle.dumps({}, protocol=2); pickleProto4 is
// pickle.dumps([], protocol=4).
var (
	pickleProto2 = []byte("\x80\x02}q\x00.")
	pickleProto4 = []byte("\x80\x04\x95\x04\x00\x00\x00\x00\x00\x00\x00]\x94.")
)

// torchZip builds an archive shaped like torch.save's zip format: the
// pickled object graph in <name>/data.pkl next to the raw tensor storages.
func torchZip(t *testing.T, pkl string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{"archive/version": []byte("3\n"), pkl: pickleProto2, "archive/data/0": {1, 2, 3, 4}} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// ct2Header is the start of a CTranslate2 model.bin (faster-whisper): a
// little-endian uint32 format version, then the length-prefixed model name.
var ct2Header = []byte("\x06\x00\x00\x00\x08\x00WhisperSpec\x00\x00\x00\x00")

func TestSniffPickle(t *testing.T) {
	tests := []struct {
		name    string
		content []byte
		want    bool
	}{
		{"pickle protocol 2", pickleProto2, true},
		{"pickle protocol 4", pickleProto4, true},
		{"torch zip", torchZip(t, "archive/data.pkl"), true},
		{"zip without pickle", torchZip(t, "archive/data.json"), false},
		{"ctranslate2", ct2Header, false},
		{"gguf", []byte("GGUF\x03\x00\x00\x00"), false},
		{"json", []byte(`{"a":1}`), false},
		{"0x80 with protocol 1", []byte("\x80\x01."), false},
		{"empty", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "f")
			if err := os.WriteFile(p, tt.content, 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := sniffPickle(p)
			if err != nil || got != tt.want {
				t.Fatalf("sniffPickle = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestSniffPickleRejectsBrokenZip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("PK\x03\x04garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sniffPickle(p); err == nil {
		t.Fatal("a zip that cannot be read was accepted")
	}
}

func TestPullRefusesPickleContent(t *testing.T) {
	for name, content := range map[string][]byte{
		"pickle.bin":    pickleProto4,
		"torch-zip.bin": torchZip(t, "archive/data.pkl"),
		"pickle.gguf":   pickleProto2, // the extension does not matter
	} {
		t.Run(name, func(t *testing.T) {
			s, m := New(t.TempDir()), testModel()
			hub := &fakeHub{files: map[string][]byte{name: content}}
			if _, err := s.Pull(context.Background(), hub, m, discard); !errors.Is(err, ErrPickleRefused) {
				t.Fatalf("err = %v, want ErrPickleRefused", err)
			}
			if s.Has(m) {
				t.Fatal("refused model is in the store")
			}
			m.AllowPickle = true
			if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
				t.Fatalf("Pull with allow_pickle: %v", err)
			}
		})
	}
}

func TestPullAcceptsCTranslate2Bin(t *testing.T) {
	s, m := New(t.TempDir()), testModel()
	hub := &fakeHub{files: map[string][]byte{"model.bin": ct2Header, "config.json": []byte(`{}`)}}
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
}
