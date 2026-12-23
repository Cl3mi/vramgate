package pki

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// keyPEMType marks a CA key encrypted by encryptKey. The salt, iteration
// count and nonce travel in the PEM headers.
const keyPEMType = "VRAMGATE ENCRYPTED PRIVATE KEY"

// Roles of a CA key, in its key file's Role header. The header is a label,
// not protected by the cipher: it lets FindRootKeys tell a root key under
// another name from an intermediate key without either passphrase.
const (
	roleRoot         = "root"
	roleIntermediate = "intermediate"
)

// kdfIterations is the PBKDF2 work factor of new key files (OWASP's 2023
// figure for HMAC-SHA256). Tests lower it; reading honours the file's count.
var kdfIterations = 600_000

// SetKDFIterationsForTest lowers the work factor of new key files and
// returns a function that restores it. Only tests call it: 600 000 rounds
// per key make suites that create CAs slow, especially under -race. It
// sets a package global: call it from TestMain or from tests that do not
// run in parallel. (The same holds for the renewStep hook.)
func SetKDFIterationsForTest(n int) (restore func()) {
	old := kdfIterations
	kdfIterations = n
	return func() { kdfIterations = old }
}

// maxKDFIterations bounds the count a key file may demand, so a corrupted
// header cannot stall a start for hours.
const maxKDFIterations = 10_000_000

// ErrPassphrase means a key file did not decrypt: the passphrase is wrong or
// the file was altered.
var ErrPassphrase = errors.New("wrong passphrase or corrupted key file")

// encryptKey seals key (PKCS #8) with AES-256-GCM under a key derived from
// the passphrase with PBKDF2-HMAC-SHA256 and a random 16-byte salt, and
// labels it with role.
func encryptKey(key *ecdsa.PrivateKey, role string, passphrase []byte) ([]byte, error) {
	if len(passphrase) == 0 {
		return nil, errors.New("encrypt key: empty passphrase")
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encrypt key: %w", err)
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	aead, err := keyAEAD(passphrase, salt, kdfIterations)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{
		Type: keyPEMType,
		Headers: map[string]string{
			"KDF": "PBKDF2-HMAC-SHA256", "Iterations": strconv.Itoa(kdfIterations), "Salt": hex.EncodeToString(salt),
			"Cipher": "AES-256-GCM", "Nonce": hex.EncodeToString(nonce), "Role": role,
		},
		Bytes: aead.Seal(nil, nonce, der, []byte(keyPEMType)),
	}), nil
}

// decryptKey reverses encryptKey.
func decryptKey(data, passphrase []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != keyPEMType {
		return nil, fmt.Errorf("decrypt key: not a %q PEM block", keyPEMType)
	}
	h := block.Headers
	if h["KDF"] != "PBKDF2-HMAC-SHA256" || h["Cipher"] != "AES-256-GCM" {
		return nil, fmt.Errorf("decrypt key: unsupported KDF %q or cipher %q", h["KDF"], h["Cipher"])
	}
	iter, err := strconv.Atoi(h["Iterations"])
	if err != nil || iter < 1 || iter > maxKDFIterations {
		return nil, fmt.Errorf("decrypt key: bad iteration count %q", h["Iterations"])
	}
	salt, err1 := hex.DecodeString(h["Salt"])
	nonce, err2 := hex.DecodeString(h["Nonce"])
	if err := errors.Join(err1, err2); err != nil || len(salt) == 0 {
		return nil, fmt.Errorf("decrypt key: bad salt or nonce header")
	}
	aead, err := keyAEAD(passphrase, salt, iter)
	if err != nil {
		return nil, err
	}
	if len(nonce) != aead.NonceSize() {
		return nil, fmt.Errorf("decrypt key: nonce is %d bytes, want %d", len(nonce), aead.NonceSize())
	}
	der, err := aead.Open(nil, nonce, block.Bytes, []byte(keyPEMType))
	if err != nil {
		return nil, ErrPassphrase
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("decrypt key: %w", err)
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("decrypt key: %T is not an ECDSA key", k)
	}
	return key, nil
}

func keyAEAD(passphrase, salt []byte, iter int) (cipher.AEAD, error) {
	k, err := pbkdf2.Key(sha256.New, string(passphrase), salt, iter, 32)
	if err != nil {
		return nil, fmt.Errorf("derive key: %w", err)
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// ReadPassphraseFile reads a CA passphrase from a file (a Docker secret),
// dropping one trailing line break. Passphrases never come from arguments or
// the environment, where other processes and logs can see them.
func ReadPassphraseFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("passphrase file: %w", err)
	}
	s := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if s == "" {
		return nil, fmt.Errorf("passphrase file %s is empty", path)
	}
	return []byte(s), nil
}
