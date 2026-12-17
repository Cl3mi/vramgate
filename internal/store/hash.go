package store

import (
	"crypto/sha1" //nolint:gosec // G505: git blob ids are SHA-1 by definition
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
)

// fileHasher hashes a file as it is written and checks it against what the
// hub advertised: the SHA-256 for LFS files, the git blob id otherwise. The
// SHA-256 is always computed, because the manifest records it.
type fileHasher struct {
	want HubFile
	sha  hash.Hash
	blob hash.Hash
	w    io.Writer
}

func newFileHasher(f HubFile) *fileHasher {
	h := &fileHasher{want: f, sha: sha256.New()}
	h.w = h.sha
	if f.SHA256 == "" {
		h.blob = sha1.New() //nolint:gosec // G401: git blob ids are SHA-1 by definition
		fmt.Fprintf(h.blob, "blob %d\x00", f.Size)
		h.w = io.MultiWriter(h.sha, h.blob)
	}
	return h
}

func (h *fileHasher) Write(p []byte) (int, error) {
	return h.w.Write(p)
}

func (h *fileHasher) sha256Hex() string {
	return hex.EncodeToString(h.sha.Sum(nil))
}

func (h *fileHasher) verify() error {
	if h.blob == nil {
		if got := h.sha256Hex(); got != h.want.SHA256 {
			return fmt.Errorf("checksum mismatch: sha256 %s, want %s", got, h.want.SHA256)
		}
		return nil
	}
	if got := hex.EncodeToString(h.blob.Sum(nil)); got != h.want.BlobID {
		return fmt.Errorf("checksum mismatch: git blob %s, want %s", got, h.want.BlobID)
	}
	return nil
}
