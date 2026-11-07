// Package platformkey holds the platform's one root secret: 32 random bytes in a file
// beside the data directory, never in the database. Nothing is encrypted with it
// directly. Each use gets its own key, derived with HKDF, so a ciphertext from one use
// can't be accepted by another.
package platformkey

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const (
	keySize = 32
	// DomainCertificates is the HKDF label for uploaded certificates' private keys.
	DomainCertificates = "angelcloud/domain-cert/v1"
)

var (
	// Location gives the key file's path. It sits beside the data directory, not in it,
	// so copying the data directory doesn't copy the key. Tests keep it per app.
	Location = func(dataDir string) string {
		return filepath.Join(filepath.Dir(dataDir), "platform.key")
	}

	mu sync.Mutex
	// Derived ciphers, by key file and label.
	aeads = map[[2]string]cipher.AEAD{}
)

// Ensure checks the key file, and creates it only when it's missing and nothing depends
// on it. Replacing a key that data depends on would make that data unreadable, so a
// missing or damaged file is an error then.
func Ensure(dataDir string, inUse bool) error {
	path := Location(dataDir)
	_, err := read(path)
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if inUse {
		return fmt.Errorf("%s is missing, and stored data is encrypted with it: restore it from your copy", path)
	}
	return create(path)
}

func read(path string) ([]byte, error) {
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("%s must be %d bytes, not %d", path, keySize, len(key))
	}
	return key, nil
}

// create writes a temporary file and links it into place, so the key file is never
// partly written and an existing one is never overwritten.
func create(path string) error {
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".platform.key-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := tmp.Write(key); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// AEAD returns the cipher derived from the platform key for label. It never creates the
// key: that's Ensure's decision.
func AEAD(dataDir, label string) (cipher.AEAD, error) {
	mu.Lock()
	defer mu.Unlock()
	path := Location(dataDir)
	if aead, ok := aeads[[2]string{path, label}]; ok {
		return aead, nil
	}
	root, err := read(path)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, root, nil, label, keySize)
	if err != nil {
		return nil, err
	}
	aead, err := NewGCM(key)
	if err != nil {
		return nil, err
	}
	aeads[[2]string{path, label}] = aead
	return aead, nil
}

// NewGCM returns AES-256-GCM for a 32-byte key.
func NewGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("key must be %d bytes, not %d", keySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal returns base64 of a random nonce and the ciphertext.
func Seal(aead cipher.AEAD, plaintext, additional []byte) (string, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, plaintext, additional)), nil
}

// Open reverses Seal.
func Open(aead cipher.AEAD, sealed string, additional []byte) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(data) < aead.NonceSize() {
		return nil, errors.New("invalid ciphertext")
	}
	return aead.Open(nil, data[:aead.NonceSize()], data[aead.NonceSize():], additional)
}
