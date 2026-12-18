package store

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
// little-endian uint32 binary version, a uint16 length of the spec name
// including its NUL, the name, and a uint32 spec revision.
var ct2Header = []byte("\x06\x00\x00\x00\x0c\x00WhisperSpec\x00\x01\x00\x00\x00")

// pickleProto0 runs `id` when unpickled by a legacy loader.
var pickleProto0 = []byte("cos\nsystem\n(S'id'\ntR.")

// tarPickle is torch's legacy tar layout: "ustar" at offset 257.
func tarPickle() []byte {
	b := make([]byte, 512)
	copy(b, "pickle")
	copy(b[257:], "ustar\x0000")
	return b
}

func safetensors() []byte {
	hdr := `{"w":{"dtype":"F32","shape":[1],"data_offsets":[0,4]}}`
	b := make([]byte, 8, 8+len(hdr)+4)
	binary.LittleEndian.PutUint64(b, uint64(len(hdr)))
	return append(append(b, hdr...), 1, 2, 3, 4)
}

// spm is the start of a SentencePiece model: piece "<unk>" with score 0.
var spm = []byte("\x0a\x0e\x0a\x05<unk>\x15\x00\x00\x00\x00\x18\x02")

func TestSniffFormat(t *testing.T) {
	big := append([]byte(strings.Repeat("a", textLimit-1)), "é"...) // rune cut at the limit
	tests := []struct {
		name    string
		file    string
		content []byte
		want    bool
	}{
		{"gguf", "m.gguf", []byte("GGUF\x03\x00\x00\x00"), true},
		{"gguf upper", "M.GGUF", []byte("GGUF\x03\x00\x00\x00"), true},
		{"gguf pickle", "m.gguf", pickleProto2, false},
		{"safetensors", "model.safetensors", safetensors(), true},
		{"safetensors long header", "m.safetensors", append([]byte{0xff, 0, 0, 0, 0, 0, 0, 0}, "{"...), false},
		{"safetensors no brace", "m.safetensors", []byte("\x01\x00\x00\x00\x00\x00\x00\x00x"), false},
		{"ctranslate2", "model.bin", ct2Header, true},
		{"ctranslate2 upper", "MODEL.BIN", ct2Header, true},
		{"sentencepiece", "sentencepiece.bpe.model", spm, true},
		{"model garbage", "tokenizer.model", []byte("not a protobuf"), false},
		{"json", "config.json", []byte(`{"a":1}`), true},
		{"text", "vocab.txt", []byte("hello\nwörld\n"), true},
		{"markdown", "README.md", []byte("# hi\n"), true},
		{"jinja", "chat_template.jinja", []byte("{{ x }}"), true},
		{"empty json", "c.json", nil, true},
		{"text cut rune at limit", "v.txt", big, true},
		{"text with NUL", "v.txt", []byte("a\x00b"), false},
		{"text invalid utf8", "v.txt", []byte("\xff\xfe"), false},
		{"pickle proto 2 bin", "pytorch_model.bin", pickleProto2, false},
		{"pickle proto 4 bin", "pytorch_model.bin", pickleProto4, false},
		{"pickle proto 0 bin", "pytorch_model.bin", pickleProto0, false},
		{"torch zip bin", "pytorch_model.bin", torchZip(t, "archive/data.pkl"), false},
		{"torch tar bin", "pytorch_model.bin", tarPickle(), false},
		{"unknown binary", "weights.dat", []byte("\x01\x02\x03\x04"), false},
		{"unknown extension text", "run.py", []byte("print(1)"), false},
		{"no extension", "weights", []byte("hello"), false},
		{"empty bin", "model.bin", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "f")
			if err := os.WriteFile(p, tt.content, 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := sniffFormat(p, tt.file)
			if err != nil || got != tt.want {
				t.Fatalf("sniffFormat(%s) = %v, %v; want %v", tt.file, got, err, tt.want)
			}
		})
	}
}

func TestPullRefusesUnrecognisedContent(t *testing.T) {
	for name, content := range map[string][]byte{
		"pickle.bin":    pickleProto4,
		"proto0.bin":    pickleProto0,
		"torch-zip.bin": torchZip(t, "archive/data.pkl"),
		"torch-tar.bin": tarPickle(),
		"pickle.gguf":   pickleProto2, // the extension does not matter
		"weights.dat":   {1, 2, 3, 4},
		"WEIGHTS.BIN":   pickleProto0,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			s, m := New(root), testModel()
			hub := &fakeHub{files: map[string][]byte{name: content}}
			if _, err := s.Pull(context.Background(), hub, m, discard); !errors.Is(err, ErrPickleRefused) {
				t.Fatalf("err = %v, want ErrPickleRefused", err)
			}
			if s.Has(m) {
				t.Fatal("refused model is in the store")
			}
			if _, err := os.Stat(s.partial(m)); !os.IsNotExist(err) {
				t.Fatalf("refused download lingers in the partial dir: %v", err)
			}
			m.AllowPickle = true
			if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
				t.Fatalf("Pull with allow_pickle: %v", err)
			}
		})
	}
}

func TestPullAcceptsKnownFormats(t *testing.T) {
	s, m := New(t.TempDir()), testModel()
	hub := &fakeHub{files: map[string][]byte{
		"model.bin":         ct2Header,
		"model.safetensors": safetensors(),
		"m.gguf":            []byte("GGUF\x03\x00\x00\x00"),
		"config.json":       []byte(`{}`),
		"vocab.txt":         []byte("a\nb\n"),
		"README.md":         []byte("# m\n"),
		"spm.model":         spm,
	}}
	if _, err := s.Pull(context.Background(), hub, m, discard); err != nil {
		t.Fatalf("Pull: %v", err)
	}
}
