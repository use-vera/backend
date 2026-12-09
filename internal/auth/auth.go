// Package auth issues and checks access tokens, and guards routes.
//
// Access tokens are short-lived and signed with Ed25519. Verifying needs only
// the public key, so no other part of the system can mint a token. Sign-in,
// refresh tokens and the sessions table arrive with the identity milestone;
// they plug in through SessionChecker.
package auth

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/httpx"
)

const (
	issuer   = "vera-api"
	audience = "vera"
)

// Principal is who a request is acting as.
type Principal struct {
	UserID    string
	SessionID string
}

type claims struct {
	SessionID string `json:"sid"`
	jwt.RegisteredClaims
}

type Tokens struct {
	private ed25519.PrivateKey
	public  ed25519.PublicKey
	ttl     time.Duration
	now     func() time.Time
}

func NewTokens(private ed25519.PrivateKey, ttl time.Duration) *Tokens {
	return &Tokens{
		private: private,
		public:  private.Public().(ed25519.PublicKey),
		ttl:     ttl,
		now:     time.Now,
	}
}

// Issue signs an access token for one session.
func (t *Tokens) Issue(userID, sessionID string) (string, time.Time, error) {
	now := t.now()
	expires := now.Add(t.ttl)
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims{
		SessionID: sessionID,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID,
			Issuer:    issuer,
			Audience:  jwt.ClaimStrings{audience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expires),
		},
	})
	signed, err := token.SignedString(t.private)
	return signed, expires, err
}

// Verify accepts only an unexpired EdDSA token from this issuer for this
// audience. Pinning the algorithm closes the classic "alg" swap attacks.
func (t *Tokens) Verify(raw string) (Principal, error) {
	var parsed claims
	_, err := jwt.ParseWithClaims(raw, &parsed,
		func(*jwt.Token) (any, error) { return t.public, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithIssuer(issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithTimeFunc(t.now),
	)
	if err != nil {
		return Principal{}, err
	}
	if parsed.Subject == "" || parsed.SessionID == "" {
		return Principal{}, errors.New("auth: token is missing its subject or session")
	}
	return Principal{UserID: parsed.Subject, SessionID: parsed.SessionID}, nil
}

// SessionChecker says whether a session is still alive. Signing out, a
// password change or a deleted account ends the session at once, without
// waiting for the access token to expire.
type SessionChecker interface {
	Active(ctx context.Context, userID, sessionID string) (bool, error)
}

type principalKey struct{}

// Require lets a request through only with a valid token for a live session.
func Require(tokens *Tokens, sessions SessionChecker) func(http.Handler) http.Handler {
	return guard(tokens, sessions, false)
}

// Optional serves signed-out callers too, for public pages such as an event.
// A token that is sent must still be valid: a bad one is refused rather than
// quietly treated as signed out, so a client never mistakes the two.
func Optional(tokens *Tokens, sessions SessionChecker) func(http.Handler) http.Handler {
	return guard(tokens, sessions, true)
}

func guard(tokens *Tokens, sessions SessionChecker, optional bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := r.Header.Get("Authorization")
			if optional && header == "" {
				next.ServeHTTP(w, r)
				return
			}
			scheme, raw, found := strings.Cut(header, " ")
			if !found || !strings.EqualFold(scheme, "Bearer") || raw == "" {
				httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
				return
			}

			principal, err := tokens.Verify(strings.TrimSpace(raw))
			if err != nil {
				httpx.Error(w, r, apierr.Unauthorized("Your session has expired. Sign in again."))
				return
			}

			active, err := sessions.Active(r.Context(), principal.UserID, principal.SessionID)
			if err != nil {
				httpx.Error(w, r, err)
				return
			}
			if !active {
				httpx.Error(w, r, apierr.Unauthorized("Your session has ended. Sign in again."))
				return
			}

			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, principal)))
		})
	}
}

// From returns who the request is acting as. Handlers behind Require always
// get a Principal; ok is false anywhere else.
func From(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalKey{}).(Principal)
	return principal, ok
}
