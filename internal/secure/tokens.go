package secure

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Crockford's alphabet: 32 symbols with I, L, O and U left out, so a code
// read aloud or typed by hand has no look-alike letters.
var codeAlphabet = base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding)

// RandomToken returns an unguessable URL-safe token carrying `bytes` bytes of
// entropy. Refresh tokens and claim links use 32.
func RandomToken(bytes int) (string, error) {
	buffer := make([]byte, bytes)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

// RandomCode returns a human-typeable code with `bytes` bytes of entropy, for
// things a person may read out, such as a ticket code.
func RandomCode(bytes int) (string, error) {
	buffer := make([]byte, bytes)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return codeAlphabet.EncodeToString(buffer), nil
}

// RandomDigits returns a numeric one-time code of the given length, drawn
// without modulo bias.
func RandomDigits(length int) (string, error) {
	var out strings.Builder
	ten := big.NewInt(10)
	for i := 0; i < length; i++ {
		digit, err := rand.Int(rand.Reader, ten)
		if err != nil {
			return "", err
		}
		out.WriteString(digit.String())
	}
	return out.String(), nil
}

// HashToken is how secrets the server issued are stored: a database leak
// then reveals no usable refresh token or sign-in code. Plain SHA-256 is
// right here because the input is already high-entropy; passwords are not,
// and use Argon2id instead.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// EqualHash compares two hashes without leaking where they differ.
func EqualHash(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

var ErrBadSignature = errors.New("secure: signature is not valid")

// Signer produces compact signed payloads: "<payload>.<signature>", both
// base64url. Ticket barcodes use it so a scanner holding only the public key
// can check a ticket is genuine with no network.
type Signer struct {
	private ed25519.PrivateKey
}

func NewSigner(private ed25519.PrivateKey) (*Signer, error) {
	if len(private) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("secure: signing key has the wrong size")
	}
	return &Signer{private: private}, nil
}

func (s *Signer) Public() ed25519.PublicKey { return s.private.Public().(ed25519.PublicKey) }

func (s *Signer) Sign(payload []byte) string {
	signature := ed25519.Sign(s.private, payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// VerifySigned returns the payload if the token was signed by the key.
func VerifySigned(public ed25519.PublicKey, token string) ([]byte, error) {
	encodedPayload, encodedSignature, found := strings.Cut(token, ".")
	if !found {
		return nil, ErrBadSignature
	}
	payload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil {
		return nil, ErrBadSignature
	}
	signature, err := base64.RawURLEncoding.DecodeString(encodedSignature)
	if err != nil || !ed25519.Verify(public, payload, signature) {
		return nil, ErrBadSignature
	}
	return payload, nil
}

// NewUUID returns a random (version 4) UUID, for rows whose id the caller
// needs before inserting them.
func NewUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
