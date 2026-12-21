// Package secret encrypts tokens at rest with AES-256-GCM, in the format the
// TypeScript SDK's adapters store them, so either SDK can read the other's.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Sealed is an encrypted token: base64 nonce, ciphertext and GCM tag.
type Sealed struct {
	Data string `json:"data"`
	IV   string `json:"iv"`
	Tag  string `json:"tag"`
}

// DecodeKey decodes a 32-byte key written as 64 hex characters or as
// base64.
func DecodeKey(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	var key []byte
	var err error
	if len(raw) == 64 && isHex(raw) {
		key, err = hex.DecodeString(raw)
	} else {
		key, err = base64.StdEncoding.DecodeString(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("secret: decoding key: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("secret: key must decode to 32 bytes, got %d; use 64 hex characters or 44 base64 characters", len(key))
	}
	return key, nil
}

// Seal encrypts plaintext with key.
func Seal(plaintext string, key []byte) (Sealed, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return Sealed{}, err
	}
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce) // never fails
	out := gcm.Seal(nil, nonce, []byte(plaintext), nil)
	data, tag := out[:len(out)-gcm.Overhead()], out[len(out)-gcm.Overhead():]
	enc := base64.StdEncoding.EncodeToString
	return Sealed{Data: enc(data), IV: enc(nonce), Tag: enc(tag)}, nil
}

// Open decrypts s with key.
func Open(s Sealed, key []byte) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	dec := base64.StdEncoding.DecodeString
	data, err1 := dec(s.Data)
	nonce, err2 := dec(s.IV)
	tag, err3 := dec(s.Tag)
	if err := errors.Join(err1, err2, err3); err != nil {
		return "", fmt.Errorf("secret: decoding sealed token: %w", err)
	}
	if len(nonce) != gcm.NonceSize() {
		return "", errors.New("secret: sealed token has a bad nonce")
	}
	plain, err := gcm.Open(nil, nonce, append(data, tag...), nil)
	if err != nil {
		return "", fmt.Errorf("secret: opening sealed token: %w", err)
	}
	return string(plain), nil
}

// IsSealed reports whether raw is a JSON Sealed value.
func IsSealed(raw json.RawMessage) bool {
	var s map[string]any
	if json.Unmarshal(raw, &s) != nil {
		return false
	}
	for _, k := range []string{"data", "iv", "tag"} {
		if _, ok := s[k].(string); !ok {
			return false
		}
	}
	return true
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secret: %w", err)
	}
	return cipher.NewGCM(block)
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}
