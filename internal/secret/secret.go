// Package secret seals values at rest with AES-256-GCM under a master key
// kept outside the data directory.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// KeySize is the master key length: 32 bytes selects AES-256.
const KeySize = 32

// ErrOpen means a sealed value could not be opened: wrong master key, wrong
// associated data, or tampered ciphertext. Deliberately not more specific.
var ErrOpen = errors.New("cannot open sealed value")

// Box seals and opens values with one master key.
type Box struct {
	aead cipher.AEAD
	rand io.Reader
}

// NewBox returns a Box for a KeySize-byte master key.
func NewBox(key []byte) (*Box, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("master key must be %d bytes, got %d", KeySize, len(key))
	}
	block, _ := aes.NewCipher(key)  // cannot fail: the key size was checked above
	aead, _ := cipher.NewGCM(block) // cannot fail: AES has 16-byte blocks
	return &Box{aead: aead, rand: rand.Reader}, nil
}

// Seal encrypts plain. aad (associated data, such as the access key ID) is
// authenticated but not stored: Open must be given the same aad, so a sealed
// value cannot be moved to another record.
func (b *Box) Seal(plain, aad []byte) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize(), b.aead.NonceSize()+len(plain)+b.aead.Overhead())
	if _, err := io.ReadFull(b.rand, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	return b.aead.Seal(nonce, nonce, plain, aad), nil
}

// Open decrypts a value produced by Seal with the same aad.
func (b *Box) Open(sealed, aad []byte) ([]byte, error) {
	n := b.aead.NonceSize()
	if len(sealed) < n+b.aead.Overhead() {
		return nil, ErrOpen
	}
	plain, err := b.aead.Open(nil, sealed[:n], sealed[n:], aad)
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}

// LoadKeyFile reads a master key written by WriteKeyFile. It refuses a file
// that other users can read.
func LoadKeyFile(path string) ([]byte, error) {
	if err := checkPrivate(path); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is chosen by the operator.
	if err != nil {
		return nil, fmt.Errorf("read master key: %w", err)
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) != KeySize {
		return nil, fmt.Errorf("master key file %s must hold %d hex characters", path, hex.EncodedLen(KeySize))
	}
	return key, nil
}

// WriteKeyFile creates path with a new random master key, readable by the
// owner only. It never overwrites an existing file: losing the master key
// makes every stored secret unreadable.
func WriteKeyFile(path string) error {
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("generate master key: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- operator-chosen path.
	if err != nil {
		return fmt.Errorf("create master key file: %w", err)
	}
	_, writeErr := fmt.Fprintln(f, hex.EncodeToString(key))
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		_ = os.Remove(path) // never leave a half-written key behind
		return fmt.Errorf("write master key: %w", err)
	}
	return nil
}
