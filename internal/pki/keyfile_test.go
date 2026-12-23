package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	// 600 000 PBKDF2 rounds per key make the suite slow under -race; the
	// count is stored in each key file, so files written here still decrypt.
	SetKDFIterationsForTest(1000)
	os.Exit(m.Run())
}

func TestEncryptedKeyRoundTrip(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	data, err := encryptKey(key, roleRoot, []byte("correct horse"))
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != keyPEMType || block.Headers["Iterations"] != "1000" || block.Headers["Salt"] == "" || block.Headers["Nonce"] == "" || block.Headers["Role"] != roleRoot {
		t.Fatalf("PEM block %+v, want type %q with KDF and role headers", block, keyPEMType)
	}
	got, err := decryptKey(data, []byte("correct horse"))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(key) {
		t.Fatal("decrypted key differs from the original")
	}
	if _, err := decryptKey(data, []byte("wrong")); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("wrong passphrase: %v, want ErrPassphrase", err)
	}
	if _, err := encryptKey(key, roleRoot, nil); err == nil {
		t.Fatal("empty passphrase accepted")
	}
	block.Headers["Iterations"] = "999999999"
	if _, err := decryptKey(pem.EncodeToMemory(block), []byte("correct horse")); err == nil {
		t.Fatal("absurd iteration count accepted")
	}
}

func TestReadPassphraseFile(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, content, want string
		ok                  bool
	}{
		{"plain", "s3cret", "s3cret", true},
		{"trailing newline", "s3cret\n", "s3cret", true},
		{"crlf", "s3cret\r\n", "s3cret", true},
		{"inner spaces kept", " a b \n", " a b ", true},
		{"empty", "", "", false},
		{"only newline", "\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name)
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := ReadPassphraseFile(p)
			if (err == nil) != tc.ok || string(got) != tc.want {
				t.Fatalf("got %q, %v; want %q (ok=%v)", got, err, tc.want, tc.ok)
			}
		})
	}
	if _, err := ReadPassphraseFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
}
