package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type sessions struct{ active bool }

func (s sessions) Active(context.Context, string, string) (bool, error) { return s.active, nil }

func newTokens(t *testing.T) (*Tokens, ed25519.PrivateKey) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return NewTokens(private, 15*time.Minute), private
}

func call(handler http.Handler, authorization string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/v2/me", nil)
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func protected(tokens *Tokens, active bool) http.Handler {
	return Require(tokens, sessions{active})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, _ := From(r.Context())
		w.Write([]byte(principal.UserID + "/" + principal.SessionID))
	}))
}

func TestAValidTokenForALiveSessionGetsThrough(t *testing.T) {
	tokens, _ := newTokens(t)
	token, _, err := tokens.Issue("user-1", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	response := call(protected(tokens, true), "Bearer "+token)
	if response.Code != http.StatusOK || response.Body.String() != "user-1/session-1" {
		t.Fatalf("got %d %q", response.Code, response.Body.String())
	}
}

func TestRequestsWithoutAUsableTokenAreRefused(t *testing.T) {
	tokens, private := newTokens(t)
	valid, _, _ := tokens.Issue("user-1", "session-1")

	otherTokens, _ := newTokens(t)
	foreign, _, _ := otherTokens.Issue("user-1", "session-1")

	expired := NewTokens(private, 15*time.Minute)
	expired.now = func() time.Time { return time.Now().Add(-time.Hour) }
	old, _, _ := expired.Issue("user-1", "session-1")

	// The classic downgrade: same claims, signed with a shared secret instead.
	hmacToken, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "user-1", "sid": "session-1", "iss": issuer, "aud": audience,
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	}).SignedString([]byte(private.Public().(ed25519.PublicKey)))

	unsigned, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": "user-1", "sid": "session-1", "iss": issuer, "aud": audience,
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)

	cases := map[string]string{
		"no header":             "",
		"not a bearer":          "Basic " + valid,
		"signed by another key": "Bearer " + foreign,
		"expired":               "Bearer " + old,
		"HMAC algorithm swap":   "Bearer " + hmacToken,
		"alg none":              "Bearer " + unsigned,
		"garbage":               "Bearer not.a.token",
	}
	for label, header := range cases {
		t.Run(label, func(t *testing.T) {
			if response := call(protected(tokens, true), header); response.Code != http.StatusUnauthorized {
				t.Fatalf("got %d, want 401", response.Code)
			}
		})
	}
}

func TestAnEndedSessionIsRefusedEvenWithAValidToken(t *testing.T) {
	tokens, _ := newTokens(t)
	token, _, _ := tokens.Issue("user-1", "session-1")
	if response := call(protected(tokens, false), "Bearer "+token); response.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", response.Code)
	}
}
