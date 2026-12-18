package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"unicode/utf8"
)

// Pulled files are checked against an allowlist of formats that cannot run
// code when loaded. The format is chosen by the (lower-cased) extension, and
// the content must then match it:
//
//	.gguf         GGUF: magic "GGUF" at offset 0
//	.safetensors  header length N (uint64 LE), 0 < N <= size-8, byte 8 is '{'
//	.bin          CTranslate2 model.bin only (see isCT2Model)
//	.model        SentencePiece ModelProto (see isSentencePiece)
//	.json .txt .md .jinja
//	              UTF-8 text: the first 64 KiB is valid UTF-8 without NUL
//
// Every other extension is refused, and so is any file whose content does not
// match its extension: a PyTorch .bin (pickle stream of any protocol, zip with
// a .pkl entry, legacy tar) is not CTranslate2, so it falls out without being
// recognised as a pickle. Extensions alone prove nothing for .bin and .gguf,
// which is why the content is always checked.

// textLimit is how much of a text file is inspected.
const textLimit = 64 << 10

// sniffFormat reports whether the file at p, named name in the model, is in
// one of the allowed formats.
func sniffFormat(p, name string) (bool, error) {
	f, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false, err
	}
	head := make([]byte, textLimit)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	head = head[:n]
	switch strings.ToLower(path.Ext(name)) {
	case ".gguf":
		return bytes.HasPrefix(head, []byte("GGUF")), nil
	case ".safetensors":
		return isSafetensors(head, st.Size()), nil
	case ".bin":
		return isCT2Model(head), nil
	case ".model":
		return isSentencePiece(head), nil
	case ".json", ".txt", ".md", ".jinja":
		return isText(head, st.Size() > int64(len(head))), nil
	}
	return false, nil
}

func isSafetensors(head []byte, size int64) bool {
	if len(head) < 9 || head[8] != '{' {
		return false
	}
	n := binary.LittleEndian.Uint64(head)
	return n > 0 && n <= uint64(size-8) //nolint:gosec // G115: size >= 9 here, the subtraction is positive
}

// isCT2Model recognises a CTranslate2 model.bin (faster-whisper). Source:
// OpenNMT/CTranslate2 src/models/model.cc, ModelReader load (lines ~623-630):
// a uint32 binary_version; for binary_version >= 2 a string (spec name) and a
// uint32 spec_revision. The string is read by consume<std::string> (lines
// ~85-92): a uint16 length that counts the trailing NUL (0 is invalid)
// followed by that many bytes. All integers are little-endian. The rule: a
// binary version of 2 to 255 (0x0280 and above, the start of a pickle with
// protocol 2 to 5, never matches), a name length of 2 to 64, an identifier of
// [A-Za-z0-9_] and the terminating NUL, and room for the revision. A tar
// header, a zip or a protocol 0 or 1 pickle (text opcodes) do not fit this.
func isCT2Model(head []byte) bool {
	if len(head) < 6 {
		return false
	}
	version := binary.LittleEndian.Uint32(head)
	if version < 2 || version > 255 {
		return false
	}
	l := int(binary.LittleEndian.Uint16(head[4:]))
	if l < 2 || l > 64 || len(head) < 6+l+4 {
		return false
	}
	name := head[6 : 6+l]
	if name[l-1] != 0 {
		return false
	}
	for _, c := range name[:l-1] {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// isSentencePiece recognises a SentencePiece ModelProto as written by the
// library: the first field is the first entry of "repeated SentencePiece
// pieces = 1", i.e. tag 0x0a, a varint length, then the entry: tag 0x0a,
// varint length, the piece text, tag 0x15 (float score).
func isSentencePiece(head []byte) bool {
	if len(head) < 4 || head[0] != 0x0a {
		return false
	}
	outer, n := binary.Uvarint(head[1:])
	if n <= 0 || outer < 7 || outer > 1<<12 {
		return false
	}
	rest := head[1+n:]
	if len(rest) < 2 || rest[0] != 0x0a {
		return false
	}
	pl, m := binary.Uvarint(rest[1:])
	if m <= 0 || pl == 0 || pl+uint64(1+m)+5 > outer || uint64(len(rest)) < uint64(1+m)+pl+1 {
		return false
	}
	end := 1 + m + int(pl) //nolint:gosec // G115: pl < outer <= 4096
	return rest[end] == 0x15 && utf8.Valid(rest[1+m:end])
}

// isText reports whether head is UTF-8 without NUL bytes. truncated says the
// file goes on, so a rune cut at the end is not an error.
func isText(head []byte, truncated bool) bool {
	if truncated {
		for i := 0; i < utf8.UTFMax-1 && len(head) > 0 && !utf8.Valid(head); i++ {
			head = head[:len(head)-1]
		}
	}
	return utf8.Valid(head) && bytes.IndexByte(head, 0) < 0
}

// errFormat explains a refusal.
func errFormat(name string) error {
	return fmt.Errorf("%w: %s is not a recognised weight or text format", ErrPickleRefused, name)
}
