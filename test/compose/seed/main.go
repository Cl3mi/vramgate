// Command seed writes a verified store entry for every model of a catalog
// without any network: store.Pull fetches the files from an in-memory hub,
// so the manifests and the speaches Hugging Face cache views are the real
// ones. Every file gets placeholder content of its format (GGUF magic, a
// safetensors header, a CTranslate2 header, UTF-8 text), which the store's
// format check accepts. The compose test seeds its fake models with it:
//
//	go run ./test/compose/seed --catalog test/compose/catalog.yaml --store "$DATA/models"
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/store"
)

func main() {
	catalogPath := flag.String("catalog", "test/compose/catalog.yaml", "model catalog file")
	storeDir := flag.String("store", "", "model store directory (required)")
	flag.Parse()
	if *storeDir == "" || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := seed(*catalogPath, *storeDir); err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

// seed pulls every model of the catalog at catalogPath into the store at
// storeDir, except those whose weights are in their image. Models already
// in the store are left as they are.
func seed(catalogPath, storeDir string) error {
	cat, err := catalog.Load(catalogPath)
	if err != nil {
		return err
	}
	hub := memHub{}
	var models []catalog.Model
	for _, m := range cat.Models {
		if !m.InImage() {
			models = append(models, m)
		}
	}
	for _, m := range models {
		files, err := fakeFiles(m)
		if err != nil {
			return fmt.Errorf("model %s: %w", m.ID, err)
		}
		hub[m.Source.Repo] = files
	}
	st := store.New(storeDir)
	for _, m := range models {
		man, err := st.Pull(context.Background(), hub, m, slog.New(slog.DiscardHandler))
		if err != nil {
			return fmt.Errorf("model %s: %w", m.ID, err)
		}
		fmt.Printf("%s: %d files\n", m.ID, len(man.Files))
	}
	return nil
}

// fakeFiles returns placeholder content for every file the model includes.
// Include patterns must be literal file names.
func fakeFiles(m catalog.Model) (map[string][]byte, error) {
	if len(m.Source.Include) == 0 {
		return nil, errors.New("source.include must list the files")
	}
	files := make(map[string][]byte, len(m.Source.Include))
	for _, p := range m.Source.Include {
		if strings.ContainsAny(p, "*?[") {
			return nil, fmt.Errorf("include pattern %q: only literal file names can be seeded", p)
		}
		content, ok := fakeContent(p)
		if !ok {
			return nil, fmt.Errorf("%s: no placeholder for this format", p)
		}
		files[p] = content
	}
	return files, nil
}

// fakeContent is the smallest content of name's format that the store's
// format check (internal/store/sniff.go) accepts.
func fakeContent(name string) ([]byte, bool) {
	switch strings.ToLower(path.Ext(name)) {
	case ".gguf":
		return []byte("GGUF\x03\x00\x00\x00placeholder"), true
	case ".safetensors": // header length (uint64 LE), then the JSON header
		header := `{"__metadata__":{"format":"pt"}}`
		return append(binary.LittleEndian.AppendUint64(nil, uint64(len(header))), header...), true
	case ".bin": // CTranslate2: version 6, the spec name with its NUL, revision 3
		return []byte("\x06\x00\x00\x00\x0c\x00WhisperSpec\x00\x03\x00\x00\x00"), true
	case ".json":
		return []byte("{}\n"), true
	case ".txt", ".md":
		return []byte("placeholder " + name + "\n"), true
	}
	return nil, false
}

// memHub serves files from memory: repo -> path -> content.
type memHub map[string]map[string][]byte

func (h memHub) ListFiles(_ context.Context, repo, _ string) ([]store.HubFile, error) {
	files, ok := h[repo]
	if !ok {
		return nil, fmt.Errorf("repo %s not found", repo)
	}
	var out []store.HubFile
	for _, p := range slices.Sorted(maps.Keys(files)) {
		sum := sha256.Sum256(files[p])
		out = append(out, store.HubFile{Path: p, Size: int64(len(files[p])), SHA256: hex.EncodeToString(sum[:])})
	}
	return out, nil
}

func (h memHub) Open(_ context.Context, repo, _, p string, offset int64) (io.ReadCloser, int64, error) {
	content, ok := h[repo][p]
	if !ok {
		return nil, 0, fmt.Errorf("%s/%s not found", repo, p)
	}
	if offset < 0 || offset > int64(len(content)) {
		return nil, 0, fmt.Errorf("%s/%s: offset %d outside the file (%d bytes)", repo, p, offset, len(content))
	}
	return io.NopCloser(bytes.NewReader(content[offset:])), offset, nil
}
