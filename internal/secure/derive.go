package secure

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// DeriveKey makes an independent 32-byte key for one purpose from a master
// key (HKDF-SHA256). Each use gets its own label, so a key used to seal job
// payloads is never the key used to hash sign-in codes.
func DeriveKey(master []byte, label string) ([]byte, error) {
	return hkdf.Key(sha256.New, master, nil, label, 32)
}

// KeyedHash is for short secrets a person types, such as a 6-digit code.
// Unlike HashToken, guessing it from a leaked table also needs the key: a
// plain hash of a 6-digit code falls to a million guesses.
func KeyedHash(key []byte, parts ...string) string {
	mac := hmac.New(sha256.New, key)
	for _, part := range parts {
		mac.Write([]byte(part))
		mac.Write([]byte{0})
	}
	return hex.EncodeToString(mac.Sum(nil))
}
