// Package crypto seals customer database credentials at rest with AES-256-GCM.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
)

// Blob layout: version(1) | keyID(1) | nonce(12) | ciphertext+tag.
// The key id lets a future rotation keep several keys and know which one sealed a blob.
const formatVersion byte = 0x01

// headerLen is the size of version + keyID.
const headerLen = 2

// ErrInvalidCiphertext is returned for any blob that cannot be opened: wrong format,
// unknown key, tampering or mismatched associated data. Causes are not distinguished
// so callers cannot be used as a decryption oracle.
var ErrInvalidCiphertext = errors.New("invalid ciphertext")

// Sealer encrypts and decrypts small secrets. It is safe for concurrent use.
type Sealer struct {
	keyID byte
	aead  cipher.AEAD
}

// CurrentKeyID identifies AMCP_ENCRYPTION_KEY. It changes when key rotation is introduced.
const CurrentKeyID byte = 0x01

// NewSealer builds a Sealer from a 32-byte AES-256 key.
func NewSealer(key []byte) (*Sealer, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("encryption key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("creating cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("creating gcm: %w", err)
	}
	return &Sealer{keyID: CurrentKeyID, aead: aead}, nil
}

// Seal encrypts plaintext. aad (associated data, e.g. the owning record's id) is
// authenticated but not stored, so the blob only opens with the same aad.
func (s *Sealer) Seal(plaintext, aad []byte) ([]byte, error) {
	nonceSize := s.aead.NonceSize()
	out := make([]byte, headerLen+nonceSize, headerLen+nonceSize+len(plaintext)+s.aead.Overhead())
	out[0], out[1] = formatVersion, s.keyID
	if _, err := rand.Read(out[headerLen:]); err != nil {
		return nil, fmt.Errorf("generating nonce: %w", err)
	}
	return s.aead.Seal(out, out[headerLen:], plaintext, s.fullAAD(aad)), nil
}

// Open decrypts a blob produced by Seal with the same aad.
func (s *Sealer) Open(blob, aad []byte) ([]byte, error) {
	nonceSize := s.aead.NonceSize()
	if len(blob) < headerLen+nonceSize+s.aead.Overhead() || blob[0] != formatVersion || blob[1] != s.keyID {
		return nil, ErrInvalidCiphertext
	}
	nonce := blob[headerLen : headerLen+nonceSize]
	plaintext, err := s.aead.Open(nil, nonce, blob[headerLen+nonceSize:], s.fullAAD(aad))
	if err != nil {
		return nil, ErrInvalidCiphertext
	}
	return plaintext, nil
}

// fullAAD binds the header into the authenticated data so version and key id cannot be altered.
func (s *Sealer) fullAAD(aad []byte) []byte {
	full := make([]byte, 0, headerLen+len(aad))
	full = append(full, formatVersion, s.keyID)
	return append(full, aad...)
}
