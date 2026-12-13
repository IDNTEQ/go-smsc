package gateway

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MinSecretKeyLen is the shortest key GW_SECRET_KEY_FILE may hold, in bytes.
const MinSecretKeyLen = 32

// SecretBox seals the secrets the gateway must be able to read back, such as
// the passwords it binds to next-hop pools with, before they are stored. It
// uses AES-256-GCM with a key derived from the secret key (HKDF-SHA256) and a
// random nonce per value. Each value is bound to its context (for a pool
// password, the pool name), so a sealed value does not open under another.
type SecretBox struct {
	aead cipher.AEAD
}

// NewSecretBox derives the sealing key from key, which must be
// MinSecretKeyLen bytes or more.
func NewSecretBox(key []byte) (*SecretBox, error) {
	if len(key) < MinSecretKeyLen {
		return nil, fmt.Errorf("the secret key must be %d bytes or more", MinSecretKeyLen)
	}
	k, err := hkdf.Key(sha256.New, key, nil, "go-smsc secret box", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &SecretBox{aead: aead}, nil
}

// Seal encrypts plain for context and returns it as base64 text.
func (b *SecretBox) Seal(plain, context string) string {
	return base64.RawStdEncoding.EncodeToString(b.aead.Seal(nil, nil, []byte(plain), []byte(context)))
}

// Open decrypts a value of Seal; it fails for another key or another context.
func (b *SecretBox) Open(sealed, context string) (string, error) {
	raw, err := base64.RawStdEncoding.DecodeString(sealed)
	if err != nil {
		return "", errors.New("not a sealed value")
	}
	plain, err := b.aead.Open(nil, nil, raw, []byte(context))
	if err != nil {
		return "", errors.New("cannot be opened with this secret key")
	}
	return string(plain), nil
}

// secretKeyName is the key file the gateway makes in its data directory when
// GW_SECRET_KEY_FILE is not set.
const secretKeyName = "secret.key"

// SecretKeyPath is the file the secret key is read from: GW_SECRET_KEY_FILE,
// else secret.key in the data directory.
func (c Config) SecretKeyPath() string {
	if c.SecretKeyFile != "" {
		return c.SecretKeyFile
	}
	return filepath.Join(c.DataDir, secretKeyName)
}

// SecretKey reads the key that seals pool passwords. With GW_SECRET_KEY_FILE
// the file must exist and hold MinSecretKeyLen bytes or more (surrounding
// white space is ignored). Without it, secret.key in the data directory is
// used, and made on the first start (32 random bytes as hex, mode 0600).
func (c Config) SecretKey() ([]byte, error) {
	if c.SecretKeyFile != "" {
		return readSecretKey(c.SecretKeyFile, "GW_SECRET_KEY_FILE")
	}
	path := c.SecretKeyPath()
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case errors.Is(err, os.ErrExist):
		return readSecretKey(path, path)
	case err != nil:
		return nil, fmt.Errorf("secret key: %w", err)
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	key := hex.EncodeToString(raw)
	if _, err := f.WriteString(key + "\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("secret key: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("secret key: %w", err)
	}
	return []byte(key), nil
}

func readSecretKey(path, name string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	key := []byte(strings.TrimSpace(string(b)))
	if len(key) < MinSecretKeyLen {
		return nil, fmt.Errorf("%s: the key must be %d bytes or more", name, MinSecretKeyLen)
	}
	return key, nil
}
