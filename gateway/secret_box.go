package gateway

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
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

// SecretBox returns the box for the key in GW_SECRET_KEY_FILE, which must
// exist and hold MinSecretKeyLen bytes or more (surrounding white space is
// ignored); nil if that is not set.
func (c Config) SecretBox() (*SecretBox, error) {
	if c.SecretKeyFile == "" {
		return nil, nil
	}
	b, err := os.ReadFile(c.SecretKeyFile)
	if err != nil {
		return nil, fmt.Errorf("GW_SECRET_KEY_FILE: %w (make a key with: openssl rand -hex 32)", err)
	}
	box, err := NewSecretBox(bytes.TrimSpace(b))
	if err != nil {
		return nil, fmt.Errorf("GW_SECRET_KEY_FILE: %w", err)
	}
	return box, nil
}

// secretCheck is a value sealed with the key that the passwords in the
// database are sealed with.
const secretCheck = "secret:check"

// Check fails if the passwords in the store are sealed with another key than
// this one. The first key a store sees becomes its key.
func (b *SecretBox) Check(store *MessageStore) error {
	if b == nil {
		return nil
	}
	if err := store.setNew(secretCheck, b.Seal("ok", secretCheck)); err != nil {
		return err
	}
	var sealed string
	if err := store.GetJSON(secretCheck, &sealed); err != nil {
		return err
	}
	if _, err := b.Open(sealed, secretCheck); err != nil {
		return errors.New("GW_SECRET_KEY_FILE holds another key than the one the pool passwords in the database are sealed with: all gateways of a database need the same key")
	}
	return nil
}
