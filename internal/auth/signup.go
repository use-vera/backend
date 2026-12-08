package auth

import (
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	signupAudience = "vera-signup"
	signupTTL      = 30 * time.Minute
)

type signupClaims struct {
	Email string `json:"email"`
	jwt.RegisteredClaims
}

// IssueSignup proves an email address was verified by code, for the short
// time between entering the code and giving a name. It is not an access
// token: it has its own audience and no session, so Verify rejects it.
func (t *Tokens) IssueSignup(email string) (string, error) {
	now := t.now()
	return jwt.NewWithClaims(jwt.SigningMethodEdDSA, signupClaims{
		Email: email,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Audience:  jwt.ClaimStrings{signupAudience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(signupTTL)),
		},
	}).SignedString(t.private)
}

// VerifySignup returns the verified email a sign-up token carries.
func (t *Tokens) VerifySignup(raw string) (string, error) {
	var parsed signupClaims
	_, err := jwt.ParseWithClaims(raw, &parsed,
		func(*jwt.Token) (any, error) { return t.public, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithIssuer(issuer),
		jwt.WithAudience(signupAudience),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(t.now),
	)
	if err != nil {
		return "", err
	}
	if parsed.Email == "" {
		return "", errors.New("auth: sign-up token has no email")
	}
	return parsed.Email, nil
}
