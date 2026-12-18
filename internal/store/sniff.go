package store

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// zipMagic starts every zip archive with a local file header.
var zipMagic = []byte("PK\x03\x04")

// sniffPickle reports whether the file at p holds pickle data, which can
// execute code when loaded: a pickle stream (protocol 2 to 5 starts with the
// PROTO opcode 0x80 and the protocol number) or a zip archive with a *.pkl
// entry, which is how torch.save writes its files. Extensions say nothing
// here: CTranslate2 (faster-whisper) and PyTorch both use .bin. A zip that
// cannot be read is an error, so a damaged archive is not let through.
func sniffPickle(p string) (bool, error) {
	f, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, len(zipMagic))
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	head = head[:n]
	if len(head) >= 2 && head[0] == 0x80 && head[1] >= 2 && head[1] <= 5 {
		return true, nil
	}
	if !bytes.Equal(head, zipMagic) {
		return false, nil
	}
	zr, err := zip.OpenReader(p)
	if err != nil {
		return false, fmt.Errorf("inspect zip archive: %w", err)
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if strings.HasSuffix(zf.Name, ".pkl") {
			return true, nil
		}
	}
	return false, nil
}
