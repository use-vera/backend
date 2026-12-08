// Package secure holds the cryptographic building blocks the rest of the
// service uses, so no feature package rolls its own.
package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// keyVersion prefixes every ciphertext, so a future key can be introduced
// and old values still decrypted while they are re-encrypted.
const keyVersion = "v1"

var ErrDecrypt = errors.New("secure: value could not be decrypted")

// FieldCipher encrypts single column values (a bank account number) with
// AES-256-GCM. Each value gets a fresh random nonce.
type FieldCipher struct {
	aead cipher.AEAD
}

func NewFieldCipher(key []byte) (*FieldCipher, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("secure: field key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &FieldCipher{aead: aead}, nil
}

// Encrypt seals plaintext. The context binds the ciphertext to where it is
// stored (for example "payout_accounts.account_number:<row id>"): a value
// copied into another row or column fails to decrypt.
func (c *FieldCipher) Encrypt(plaintext, context string) (string, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), []byte(context))
	return keyVersion + "." + base64.RawStdEncoding.EncodeToString(sealed), nil
}

func (c *FieldCipher) Decrypt(ciphertext, context string) (string, error) {
	version, encoded, found := strings.Cut(ciphertext, ".")
	if !found || version != keyVersion {
		return "", ErrDecrypt
	}
	sealed, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil || len(sealed) < c.aead.NonceSize() {
		return "", ErrDecrypt
	}
	nonce, body := sealed[:c.aead.NonceSize()], sealed[c.aead.NonceSize():]
	plaintext, err := c.aead.Open(nil, nonce, body, []byte(context))
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plaintext), nil
}
