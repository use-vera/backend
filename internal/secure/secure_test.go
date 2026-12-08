package secure

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
)

func TestFieldCipherRoundTripAndTamperDetection(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	cipher, err := NewFieldCipher(key)
	if err != nil {
		t.Fatal(err)
	}

	sealed, err := cipher.Encrypt("0123456789", "payout_accounts.account_number:row-1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "0123456789") {
		t.Fatal("ciphertext contains the plaintext")
	}
	again, _ := cipher.Encrypt("0123456789", "payout_accounts.account_number:row-1")
	if sealed == again {
		t.Fatal("two encryptions of the same value must differ")
	}

	plain, err := cipher.Decrypt(sealed, "payout_accounts.account_number:row-1")
	if err != nil || plain != "0123456789" {
		t.Fatalf("Decrypt = %q, %v", plain, err)
	}
	if _, err := cipher.Decrypt(sealed, "payout_accounts.account_number:row-2"); err != ErrDecrypt {
		t.Fatalf("a value moved to another row must not decrypt, got %v", err)
	}
	tampered := sealed[:len(sealed)-2] + "AA"
	if _, err := cipher.Decrypt(tampered, "payout_accounts.account_number:row-1"); err != ErrDecrypt {
		t.Fatalf("a tampered value must not decrypt, got %v", err)
	}
}

func TestFieldCipherRejectsShortKeys(t *testing.T) {
	if _, err := NewFieldCipher(make([]byte, 16)); err == nil {
		t.Fatal("want an error for a 16-byte key")
	}
}

func TestSignedTokensVerifyAndRejectForgery(t *testing.T) {
	_, private, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := NewSigner(private)
	if err != nil {
		t.Fatal(err)
	}

	token := signer.Sign([]byte(`{"ticket":"abc"}`))
	payload, err := VerifySigned(signer.Public(), token)
	if err != nil || string(payload) != `{"ticket":"abc"}` {
		t.Fatalf("VerifySigned = %q, %v", payload, err)
	}

	_, otherPrivate, _ := ed25519.GenerateKey(rand.Reader)
	other, _ := NewSigner(otherPrivate)
	forged := other.Sign([]byte(`{"ticket":"abc"}`))
	if _, err := VerifySigned(signer.Public(), forged); err != ErrBadSignature {
		t.Fatalf("a token signed by another key must fail, got %v", err)
	}

	_, signature, _ := strings.Cut(token, ".")
	swapped := other.Sign([]byte(`{"ticket":"vip"}`))
	swappedPayload, _, _ := strings.Cut(swapped, ".")
	if _, err := VerifySigned(signer.Public(), swappedPayload+"."+signature); err != ErrBadSignature {
		t.Fatalf("a swapped payload must fail, got %v", err)
	}
}

func TestRandomValuesAreUniqueAndWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		token, err := RandomToken(32)
		if err != nil || len(token) != 43 || seen[token] {
			t.Fatalf("bad token %q (%v)", token, err)
		}
		seen[token] = true
	}

	code, _ := RandomCode(10)
	if len(code) != 16 || strings.ContainsAny(code, "ILOU") {
		t.Fatalf("code %q should be 16 characters with no I, L, O or U", code)
	}

	digits, _ := RandomDigits(6)
	if len(digits) != 6 || strings.Trim(digits, "0123456789") != "" {
		t.Fatalf("digits %q should be 6 numerals", digits)
	}
}

func TestHashTokenIsStableAndComparable(t *testing.T) {
	first, again, other := HashToken("a"), HashToken("a"), HashToken("b")
	if first != again || first == other {
		t.Fatal("hash must be deterministic and distinct per input")
	}
	if !EqualHash(first, again) || EqualHash(first, other) {
		t.Fatal("EqualHash disagrees with equality")
	}
}
