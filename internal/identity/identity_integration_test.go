//go:build integration

package identity_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/testapp"
)

func TestSignUpThenSignInAgain(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada Obi")

	me := a.Call("GET", "/me", ada.Access, nil).Expect(t, 200, "")
	user := me.Data["user"].(map[string]any)
	if user["fullName"] != "Ada Obi" || user["email"] != ada.Email || user["onboardingCompleted"] != false {
		t.Fatalf("unexpected profile: %v", user)
	}
	if me.Queries != 1 {
		t.Fatalf("GET /me used %d queries; it needs 1", me.Queries)
	}

	// The phone number is stored sealed, never in the clear.
	var stored string
	if err := a.Pool.QueryRow(context.Background(), "SELECT phone_encrypted FROM users WHERE id = $1", ada.UserID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "v1.") || strings.Contains(stored, "801") {
		t.Fatalf("phone is not encrypted: %q", stored)
	}

	// Coming back later: the same email signs straight in.
	a.Pool.Exec(context.Background(), "UPDATE email_codes SET last_sent_at = now() - interval '1 minute' WHERE email = $1", ada.Email)
	a.Call("POST", "/auth/code", "", map[string]any{"email": ada.Email}).Expect(t, 200, "")
	again := a.Call("POST", "/auth/code/verify", "", map[string]any{"email": ada.Email, "code": a.Outbox.Code(t, ada.Email)}).Expect(t, 200, "")
	if again.Data["status"] != "signed_in" || again.Data["user"].(map[string]any)["id"] != ada.UserID {
		t.Fatalf("an existing account should sign in: %v", again.Data)
	}
	if again.Queries > 8 {
		t.Fatalf("sign-in used %d queries; the write budget is 8", again.Queries)
	}
}

func TestRequestingACodeRevealsNothingAboutAccounts(t *testing.T) {
	a := testapp.New(t)
	existing := a.SignUp("Bola Ade")
	a.Pool.Exec(context.Background(), "DELETE FROM email_codes WHERE email = $1", existing.Email)

	known := a.Call("POST", "/auth/code", "", map[string]any{"email": existing.Email}).Expect(t, 200, "")
	unknownEmail := testapp.NewEmail()
	unknown := a.Call("POST", "/auth/code", "", map[string]any{"email": unknownEmail}).Expect(t, 200, "")

	delete(known.Data, "email")
	delete(unknown.Data, "email")
	if fmt.Sprint(known.Data) != fmt.Sprint(unknown.Data) {
		t.Fatalf("responses differ: %v vs %v", known.Data, unknown.Data)
	}
}

func TestCodeRules(t *testing.T) {
	a := testapp.New(t)

	t.Run("asking again too soon is refused", func(t *testing.T) {
		email := testapp.NewEmail()
		a.Call("POST", "/auth/code", "", map[string]any{"email": email}).Expect(t, 200, "")
		refused := a.Call("POST", "/auth/code", "", map[string]any{"email": email}).Expect(t, 429, "OTP_COOLDOWN")
		if refused.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
	})

	t.Run("five sends an hour from one network, thirty a day in all", func(t *testing.T) {
		email := testapp.NewEmail()
		from := func(network string) testapp.Response {
			r := a.CallWith("POST", "/auth/code", "", map[string]any{"email": email}, map[string]string{"X-Forwarded-For": network})
			a.Pool.Exec(context.Background(), "UPDATE email_codes SET last_sent_at = now() - interval '1 minute' WHERE email = $1", email)
			return r
		}
		for i := 0; i < 5; i++ {
			from("203.0.113.7").Expect(t, 200, "")
		}
		from("203.0.113.7").Expect(t, 429, "OTP_SEND_LIMIT")
		// Someone else asking for codes to this email doesn't lock its owner out.
		from("198.51.100.20").Expect(t, 200, "")
		// Addresses in one IPv6 /64 are one network.
		for i := 1; i <= 5; i++ {
			from(fmt.Sprintf("2001:db8:aa:bb::%d", i)).Expect(t, 200, "")
		}
		from("2001:db8:aa:bb::99").Expect(t, 429, "OTP_SEND_LIMIT")
		// The inbox's daily ceiling holds whatever the network.
		a.Pool.Exec(context.Background(), "UPDATE email_codes SET sends_in_window = 30 WHERE email = $1", email)
		from("192.0.2.200").Expect(t, 429, "OTP_SEND_LIMIT")
	})

	t.Run("a code works once", func(t *testing.T) {
		email := testapp.NewEmail()
		a.Call("POST", "/auth/code", "", map[string]any{"email": email}).Expect(t, 200, "")
		code := a.Outbox.Code(t, email)
		a.Call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": code}).Expect(t, 200, "")
		a.Call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": code}).Expect(t, 400, "OTP_EXPIRED")
	})

	t.Run("five wrong guesses lock the code, even for the right one", func(t *testing.T) {
		email := testapp.NewEmail()
		a.Call("POST", "/auth/code", "", map[string]any{"email": email}).Expect(t, 200, "")
		code := a.Outbox.Code(t, email)
		wrong := "000000"
		if code == wrong {
			wrong = "111111"
		}
		for i := 0; i < 5; i++ {
			a.Call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": wrong}).Expect(t, 400, "OTP_INVALID")
		}
		a.Call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": code}).Expect(t, 429, "OTP_LOCKED")
	})

	t.Run("an expired code is refused", func(t *testing.T) {
		email := testapp.NewEmail()
		a.Call("POST", "/auth/code", "", map[string]any{"email": email}).Expect(t, 200, "")
		a.Pool.Exec(context.Background(), "UPDATE email_codes SET expires_at = now() - interval '1 second' WHERE email = $1", email)
		a.Call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": a.Outbox.Code(t, email)}).Expect(t, 400, "OTP_EXPIRED")
	})

	t.Run("a code for one inbox doesn't work for another", func(t *testing.T) {
		first, second := testapp.NewEmail(), testapp.NewEmail()
		a.Call("POST", "/auth/code", "", map[string]any{"email": first}).Expect(t, 200, "")
		a.Call("POST", "/auth/code", "", map[string]any{"email": second}).Expect(t, 200, "")
		if a.Outbox.Code(t, first) != a.Outbox.Code(t, second) {
			a.Call("POST", "/auth/code/verify", "", map[string]any{"email": second, "code": a.Outbox.Code(t, first)}).Expect(t, 400, "OTP_INVALID")
		}
	})

	t.Run("the stored code is not the code", func(t *testing.T) {
		email := testapp.NewEmail()
		a.Call("POST", "/auth/code", "", map[string]any{"email": email}).Expect(t, 200, "")
		var hash string
		a.Pool.QueryRow(context.Background(), "SELECT code_hash FROM email_codes WHERE email = $1", email).Scan(&hash)
		if len(hash) != 64 {
			t.Fatalf("unexpected stored value %q", hash)
		}
		if hash == secure.HashToken(a.Outbox.Code(t, email)) {
			t.Fatal("the code is stored as a plain hash, which a million guesses would break")
		}
	})
}

func TestTokensThatAreNotAccessTokensAreRefused(t *testing.T) {
	a := testapp.New(t)
	email := testapp.NewEmail()
	a.Call("POST", "/auth/code", "", map[string]any{"email": email}).Expect(t, 200, "")
	verified := a.Call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": a.Outbox.Code(t, email)}).Expect(t, 200, "")

	// A sign-up token proves an email, not an account.
	a.Call("GET", "/me", verified.Data["signupToken"].(string), nil).Expect(t, 401, "UNAUTHORIZED")
	a.Call("GET", "/me", "", nil).Expect(t, 401, "UNAUTHORIZED")

	// And an access token is not a sign-up token.
	ada := a.SignUp("Ada")
	a.Call("POST", "/auth/signup", "", map[string]any{"signupToken": ada.Access, "fullName": "Mallory"}).Expect(t, 401, "SIGNUP_TOKEN_INVALID")
}

func TestRefreshRotatesAndDetectsAStolenToken(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")

	refreshed := a.Call("POST", "/auth/refresh", "", map[string]any{"refreshToken": ada.Refresh}).Expect(t, 200, "")
	newAccess, newRefresh, sessionID := testapp.Session(refreshed.Data)
	if sessionID != ada.SessionID || newRefresh == ada.Refresh {
		t.Fatal("refresh must keep the session and replace the refresh token")
	}
	if refreshed.Queries > 3 {
		t.Fatalf("refresh used %d queries", refreshed.Queries)
	}
	a.Call("GET", "/me", newAccess, nil).Expect(t, 200, "")

	// Reusing the old token straight away is a network race: refused, but
	// the session lives.
	a.Call("POST", "/auth/refresh", "", map[string]any{"refreshToken": ada.Refresh}).Expect(t, 401, "UNAUTHORIZED")
	a.Call("GET", "/me", newAccess, nil).Expect(t, 200, "")

	// Reusing it later means someone copied it: the whole session ends, for
	// the thief and the owner alike.
	a.Pool.Exec(context.Background(), "UPDATE sessions SET rotated_at = now() - interval '1 minute' WHERE id = $1", ada.SessionID)
	a.Call("POST", "/auth/refresh", "", map[string]any{"refreshToken": ada.Refresh}).Expect(t, 401, "UNAUTHORIZED")
	a.Call("GET", "/me", newAccess, nil).Expect(t, 401, "UNAUTHORIZED")
	a.Call("POST", "/auth/refresh", "", map[string]any{"refreshToken": newRefresh}).Expect(t, 401, "UNAUTHORIZED")

	var reason string
	a.Pool.QueryRow(context.Background(), "SELECT revoked_reason FROM sessions WHERE id = $1", ada.SessionID).Scan(&reason)
	if reason != "refresh_token_reuse" {
		t.Fatalf("revoked_reason = %q", reason)
	}
}

func TestSigningOutEndsAccessAtOnce(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")

	a.Call("GET", "/me", ada.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/auth/signout", "", map[string]any{"refreshToken": ada.Refresh}).Expect(t, 200, "")

	// The access token has minutes left on its clock and is refused anyway.
	a.Call("GET", "/me", ada.Access, nil).Expect(t, 401, "UNAUTHORIZED")
	a.Call("POST", "/auth/refresh", "", map[string]any{"refreshToken": ada.Refresh}).Expect(t, 401, "UNAUTHORIZED")
	// Signing out twice is fine.
	a.Call("POST", "/auth/signout", "", map[string]any{"refreshToken": ada.Refresh}).Expect(t, 200, "")
}

func TestSessionsBelongToTheirOwner(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	mallory := a.SignUp("Mallory")

	// A second device for Ada.
	a.Pool.Exec(context.Background(), "DELETE FROM email_codes WHERE email = $1", ada.Email)
	a.Call("POST", "/auth/code", "", map[string]any{"email": ada.Email}).Expect(t, 200, "")
	second := a.Call("POST", "/auth/code/verify", "", map[string]any{"email": ada.Email, "code": a.Outbox.Code(t, ada.Email)}).Expect(t, 200, "")
	secondAccess, _, secondID := testapp.Session(second.Data)

	listed := a.Call("GET", "/sessions", ada.Access, nil).Expect(t, 200, "")
	sessions := listed.Data["sessions"].([]any)
	if len(sessions) != 2 || listed.Queries != 1 {
		t.Fatalf("want 2 sessions in 1 query, got %d in %d", len(sessions), listed.Queries)
	}

	// Mallory can't end Ada's session, and can't tell it exists.
	a.Call("DELETE", "/sessions/"+ada.SessionID, mallory.Access, nil).Expect(t, 404, "NOT_FOUND")
	a.Call("DELETE", "/sessions/not-a-uuid", mallory.Access, nil).Expect(t, 404, "NOT_FOUND")
	a.Call("GET", "/me", ada.Access, nil).Expect(t, 200, "")

	// Mallory ending "all other sessions" touches only her own.
	a.Call("POST", "/sessions/revoke-others", mallory.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/me", ada.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/me", secondAccess, nil).Expect(t, 200, "")

	// Ada ends her other device.
	a.Call("DELETE", "/sessions/"+secondID, ada.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/me", secondAccess, nil).Expect(t, 401, "UNAUTHORIZED")
	a.Call("GET", "/me", ada.Access, nil).Expect(t, 200, "")
}

func TestProfileUpdatesAreValidatedAndScoped(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	bola := a.SignUp("Bola")
	handle := "ada." + strings.ToLower(testapp.NewEmail()[5:13])

	available := a.Call("GET", "/handles/"+handle, ada.Access, nil).Expect(t, 200, "")
	if available.Data["available"] != true {
		t.Fatalf("a fresh handle should be available: %v", available.Data)
	}

	updated := a.Call("PATCH", "/me", ada.Access, map[string]any{"handle": "@" + strings.ToUpper(handle), "bio": "  Lagos nights  ", "city": "Lagos"}).Expect(t, 200, "")
	user := updated.Data["user"].(map[string]any)
	if user["handle"] != handle || user["bio"] != "Lagos nights" || user["fullName"] != "Ada" {
		t.Fatalf("unexpected profile: %v", user)
	}
	if updated.Queries != 1 {
		t.Fatalf("PATCH /me used %d queries; it needs 1", updated.Queries)
	}

	taken := a.Call("GET", "/handles/"+handle, bola.Access, nil).Expect(t, 200, "")
	if taken.Data["available"] != false {
		t.Fatal("a taken handle must not be available")
	}
	a.Call("PATCH", "/me", bola.Access, map[string]any{"handle": handle}).Expect(t, 409, "HANDLE_TAKEN")
	// Case can't be used to take someone's handle either.
	a.Call("PATCH", "/me", bola.Access, map[string]any{"handle": strings.ToUpper(handle)}).Expect(t, 409, "HANDLE_TAKEN")

	for label, body := range map[string]map[string]any{
		"reserved handle":           {"handle": "admin"},
		"handle with a bad symbol":  {"handle": "ada!"},
		"handle ending in a dot":    {"handle": "ada."},
		"picture on another server": {"avatarUrl": "https://evil.example/a.png"},
		"picture over http":         {"avatarUrl": "http://res.cloudinary.com/vera/a.png"},
		"empty name":                {"fullName": "   "},
		"bio too long":              {"bio": strings.Repeat("x", 281)},
	} {
		if got := a.Call("PATCH", "/me", bola.Access, body); got.Status != 400 && got.Status != 409 {
			t.Errorf("%s: got %d %s", label, got.Status, got.Code)
		}
	}

	// Fields a client must never set are rejected, not ignored.
	for _, field := range []string{"isAdmin", "email", "id"} {
		a.Call("PATCH", "/me", bola.Access, map[string]any{field: "x"}).Expect(t, 400, "UNKNOWN_FIELD")
	}
	var isAdmin bool
	a.Pool.QueryRow(context.Background(), "SELECT is_admin FROM users WHERE id = $1", bola.UserID).Scan(&isAdmin)
	if isAdmin {
		t.Fatal("a client made itself an admin")
	}
}

func TestSignInIsRateLimitedPerCaller(t *testing.T) {
	a := testapp.New(t)
	var last testapp.Response
	for i := 0; i < 301; i++ {
		last = a.Call("POST", "/auth/code/verify", "", map[string]any{"email": testapp.NewEmail(), "code": "123456"})
	}
	last.Expect(t, 429, "RATE_LIMITED")
}

func TestSensitiveActionsAreAudited(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	a.Call("POST", "/auth/signout", "", map[string]any{"refreshToken": ada.Refresh}).Expect(t, 200, "")

	rows, err := a.Pool.Query(context.Background(), "SELECT action FROM audit_log WHERE actor_id = $1 ORDER BY id", ada.UserID)
	if err != nil {
		t.Fatal(err)
	}
	actions, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	if fmt.Sprint(actions) != "[user.created session.revoked]" {
		t.Fatalf("audit trail = %v", actions)
	}
}
