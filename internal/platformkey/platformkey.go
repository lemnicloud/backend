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
	"strings"
	"sync"
)

const (
	keySize = 32
	// DomainCertificates is the HKDF label for uploaded certificates' private keys.
	DomainCertificates = "angelcloud/domain-cert/v1"
	// namespaceWrap is the HKDF label for the key that wraps namespace keys.
	namespaceWrap = "angelcloud/namespace-wrap/v1"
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

// NewNamespaceKey makes a namespace's key and returns it wrapped with the platform key.
// The namespace id is the additional data, so a wrapped key can't move to another namespace.
func NewNamespaceKey(dataDir, namespaceID string) (string, error) {
	aead, err := AEAD(dataDir, namespaceWrap)
	if err != nil {
		return "", err
	}
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return "", err
	}
	return Seal(aead, key, []byte(namespaceID))
}

// namespaceDerived unwraps a namespace's key and derives the key for label. The namespace id
// is the salt, so equal namespace keys would still derive different keys.
func namespaceDerived(dataDir, namespaceID, wrapped, label string) ([]byte, error) {
	aead, err := AEAD(dataDir, namespaceWrap)
	if err != nil {
		return nil, err
	}
	key, err := Open(aead, wrapped, []byte(namespaceID))
	if err != nil {
		return nil, fmt.Errorf("unwrapping the namespace key: %w", err)
	}
	return hkdf.Key(sha256.New, key, []byte(namespaceID), label, keySize)
}

// ZFSKey returns the raw key of a namespace's encrypted datasets.
func ZFSKey(dataDir, namespaceID, wrapped string) ([]byte, error) {
	return namespaceDerived(dataDir, namespaceID, wrapped, "angelcloud/zfs/v1")
}

// EnvCipher returns the cipher for a namespace's environment variables.
func EnvCipher(dataDir, namespaceID, wrapped string) (cipher.AEAD, error) {
	key, err := namespaceDerived(dataDir, namespaceID, wrapped, "angelcloud/env/v1")
	if err != nil {
		return nil, err
	}
	return NewGCM(key)
}

const envPrefix = "v1:"

// The additional data ties a value to its variable, so it can't be moved to another one.
func envAdditional(namespaceID, serviceID, key string) []byte {
	return []byte(namespaceID + "/" + serviceID + "/" + key)
}

// SealEnv encrypts one environment variable's value.
func SealEnv(aead cipher.AEAD, namespaceID, serviceID, key, value string) (string, error) {
	sealed, err := Seal(aead, []byte(value), envAdditional(namespaceID, serviceID, key))
	if err != nil {
		return "", err
	}
	return envPrefix + sealed, nil
}

// OpenEnv reverses SealEnv.
func OpenEnv(aead cipher.AEAD, namespaceID, serviceID, key, sealed string) (string, error) {
	body, ok := strings.CutPrefix(sealed, envPrefix)
	if !ok {
		return "", errors.New("unknown ciphertext format")
	}
	value, err := Open(aead, body, envAdditional(namespaceID, serviceID, key))
	return string(value), err
}

// DataCipher returns the cipher for a namespace's stored fields: S3 secret keys, repository
// URLs and editor source code.
func DataCipher(dataDir, namespaceID, wrapped string) (cipher.AEAD, error) {
	key, err := namespaceDerived(dataDir, namespaceID, wrapped, "angelcloud/data/v1")
	if err != nil {
		return nil, err
	}
	return NewGCM(key)
}

// The additional data ties a value to its field and record, so it can't be moved to another.
func fieldAdditional(namespaceID, collection, recordID, field string) []byte {
	return []byte(namespaceID + "/" + collection + "/" + recordID + "/" + field)
}

// SealField encrypts one stored field's value. An empty value stays empty, so "not set" is
// still visible without a key.
func SealField(aead cipher.AEAD, namespaceID, collection, recordID, field, value string) (string, error) {
	if value == "" {
		return "", nil
	}
	sealed, err := Seal(aead, []byte(value), fieldAdditional(namespaceID, collection, recordID, field))
	if err != nil {
		return "", err
	}
	return envPrefix + sealed, nil
}

// OpenField reverses SealField.
func OpenField(aead cipher.AEAD, namespaceID, collection, recordID, field, sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	body, ok := strings.CutPrefix(sealed, envPrefix)
	if !ok {
		return "", errors.New("unknown ciphertext format")
	}
	value, err := Open(aead, body, fieldAdditional(namespaceID, collection, recordID, field))
	return string(value), err
}

// CertificateCipher separates a namespace's TLS assets from its other secrets.
func CertificateCipher(dataDir, namespaceID, wrapped string) (cipher.AEAD, error) {
	key, err := namespaceDerived(dataDir, namespaceID, wrapped, "angelcloud/certificates/v1")
	if err != nil {
		return nil, err
	}
	return NewGCM(key)
}

// StorageSessionKey derives the backend-only key used to scope edge credentials
// to a particular runner process and edge credential generation.
func StorageSessionKey(dataDir string) ([]byte, error) {
	key, err := read(Location(dataDir))
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, key, nil, "angelcloud/storage-session/v1", 32)
}

// APIKeyHashKey derives the key that digests namespace API key tokens. A copied database
// without the platform key can't check or forge a token.
func APIKeyHashKey(dataDir string) ([]byte, error) {
	key, err := read(Location(dataDir))
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, key, nil, "angelcloud/api-key/v1", 32)
}

// OAuthTokenHashKey derives the key for OAuth request, code, and token digests.
func OAuthTokenHashKey(dataDir string) ([]byte, error) {
	key, err := read(Location(dataDir))
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, key, nil, "angelcloud/oauth-token/v1", 32)
}
