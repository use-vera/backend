//go:build integration

package identity_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/config"
	"github.com/use-vera/backend/internal/db"
	"github.com/use-vera/backend/internal/identity"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/ratelimit"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/server"
)

// outbox stands in for the job queue and keeps the emails "sent".
type outbox struct {
	mu       sync.Mutex
	messages map[string]mail.Message
}

func (o *outbox) EnqueueEmail(_ context.Context, _ pgx.Tx, message mail.Message) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.messages[message.To] = message
	return nil
}

var codePattern = regexp.MustCompile(`\b\d{6}\b`)

func (o *outbox) code(t *testing.T, email string) string {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	message, ok := o.messages[email]
	if !ok {
		t.Fatalf("no email was queued for %s", email)
	}
	return codePattern.FindString(message.Text)
}

type app struct {
	t       *testing.T
	handler http.Handler
	pool    *pgxpool.Pool
	outbox  *outbox
	tokens  *auth.Tokens
}

func newApp(t *testing.T) *app {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://vera:vera@localhost:5544/vera?sslmode=disable"
	}
	pool, err := db.Open(context.Background(), db.Options{URL: url, MaxConns: 8, StatementTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("opening the test database (run `make up && make migrate`): %v", err)
	}
	t.Cleanup(pool.Close)

	cache := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { cache.Close() })

	fieldKey := make([]byte, 32)
	rand.Read(fieldKey)
	cipher, _ := secure.NewFieldCipher(fieldKey)
	_, private, _ := ed25519.GenerateKey(rand.Reader)
	tokens := auth.NewTokens(private, 15*time.Minute)
	revocations := identity.NewRevocations(cache, 15*time.Minute)
	box := &outbox{messages: map[string]mail.Message{}}

	service, err := identity.NewService(identity.Options{
		Pool: pool, Tokens: tokens, Cipher: cipher, FieldKey: fieldKey,
		Emails: box, Revocations: revocations, RefreshTTL: 30 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	handlers := identity.NewHandlers(service, tokens, revocations, ratelimit.New(cache))

	return &app{
		t: t, pool: pool, outbox: box, tokens: tokens,
		handler: server.NewRouter(server.Deps{
			Config: &config.Config{Env: config.Test, MaxBodyBytes: 1 << 20, SlowRequest: time.Minute, MaxQueries: 3, MaxWriteQueries: 8},
			Routes: []func(chi.Router){handlers.Routes},
		}),
	}
}

type response struct {
	Status  int
	Code    string
	Message string
	Data    map[string]any
	Queries int
	Header  http.Header
}

var queriesPattern = regexp.MustCompile(`desc="(\d+) queries"`)

func (a *app) call(method, path, token string, body any) response {
	a.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, "/v2"+path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	a.handler.ServeHTTP(recorder, request)

	var envelope struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		a.t.Fatalf("%s %s: response is not JSON: %s", method, path, recorder.Body.String())
	}
	queries := -1
	if match := queriesPattern.FindStringSubmatch(recorder.Header().Get("Server-Timing")); match != nil {
		queries, _ = strconv.Atoi(match[1])
	}
	return response{Status: recorder.Code, Code: envelope.Code, Message: envelope.Message, Data: envelope.Data, Queries: queries, Header: recorder.Header()}
}

func (r response) expect(t *testing.T, status int, code string) response {
	t.Helper()
	if r.Status != status || r.Code != code {
		t.Fatalf("got %d %q (%s), want %d %q", r.Status, r.Code, r.Message, status, code)
	}
	return r
}

func newEmail() string {
	token, _ := secure.RandomCode(8)
	return fmt.Sprintf("test-%s@example.com", strings.ToLower(token))
}

type signedIn struct {
	Email, UserID, SessionID, Access, Refresh string
}

func session(data map[string]any) (access, refresh, id string) {
	s := data["session"].(map[string]any)
	return s["accessToken"].(string), s["refreshToken"].(string), s["sessionId"].(string)
}

// signUp takes a brand-new email through the whole flow.
func (a *app) signUp(name string) signedIn {
	a.t.Helper()
	email := newEmail()
	a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(a.t, 200, "")
	verified := a.call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": a.outbox.code(a.t, email)}).expect(a.t, 200, "")
	if verified.Data["status"] != "needs_profile" {
		a.t.Fatalf("a new email should need a profile, got %v", verified.Data)
	}
	created := a.call("POST", "/auth/signup", "", map[string]any{
		"signupToken": verified.Data["signupToken"], "fullName": name, "phoneNumber": "+234 801 234 5678",
		"device": map[string]any{"name": "Test iPhone", "platform": "ios", "appVersion": "2.0.0"},
	}).expect(a.t, 201, "")
	access, refresh, id := session(created.Data)
	return signedIn{Email: email, UserID: created.Data["user"].(map[string]any)["id"].(string), SessionID: id, Access: access, Refresh: refresh}
}

func TestSignUpThenSignInAgain(t *testing.T) {
	a := newApp(t)
	ada := a.signUp("Ada Obi")

	me := a.call("GET", "/me", ada.Access, nil).expect(t, 200, "")
	user := me.Data["user"].(map[string]any)
	if user["fullName"] != "Ada Obi" || user["email"] != ada.Email || user["onboardingCompleted"] != false {
		t.Fatalf("unexpected profile: %v", user)
	}
	if me.Queries != 1 {
		t.Fatalf("GET /me used %d queries; it needs 1", me.Queries)
	}

	// The phone number is stored sealed, never in the clear.
	var stored string
	if err := a.pool.QueryRow(context.Background(), "SELECT phone_encrypted FROM users WHERE id = $1", ada.UserID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "v1.") || strings.Contains(stored, "801") {
		t.Fatalf("phone is not encrypted: %q", stored)
	}

	// Coming back later: the same email signs straight in.
	a.pool.Exec(context.Background(), "UPDATE email_codes SET last_sent_at = now() - interval '1 minute' WHERE email = $1", ada.Email)
	a.call("POST", "/auth/code", "", map[string]any{"email": ada.Email}).expect(t, 200, "")
	again := a.call("POST", "/auth/code/verify", "", map[string]any{"email": ada.Email, "code": a.outbox.code(t, ada.Email)}).expect(t, 200, "")
	if again.Data["status"] != "signed_in" || again.Data["user"].(map[string]any)["id"] != ada.UserID {
		t.Fatalf("an existing account should sign in: %v", again.Data)
	}
	if again.Queries > 8 {
		t.Fatalf("sign-in used %d queries; the write budget is 8", again.Queries)
	}
}

func TestRequestingACodeRevealsNothingAboutAccounts(t *testing.T) {
	a := newApp(t)
	existing := a.signUp("Bola Ade")
	a.pool.Exec(context.Background(), "DELETE FROM email_codes WHERE email = $1", existing.Email)

	known := a.call("POST", "/auth/code", "", map[string]any{"email": existing.Email}).expect(t, 200, "")
	unknownEmail := newEmail()
	unknown := a.call("POST", "/auth/code", "", map[string]any{"email": unknownEmail}).expect(t, 200, "")

	delete(known.Data, "email")
	delete(unknown.Data, "email")
	if fmt.Sprint(known.Data) != fmt.Sprint(unknown.Data) {
		t.Fatalf("responses differ: %v vs %v", known.Data, unknown.Data)
	}
}

func TestCodeRules(t *testing.T) {
	a := newApp(t)

	t.Run("asking again too soon is refused", func(t *testing.T) {
		email := newEmail()
		a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(t, 200, "")
		refused := a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(t, 429, "OTP_COOLDOWN")
		if refused.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
	})

	t.Run("five sends an hour", func(t *testing.T) {
		email := newEmail()
		for i := 0; i < 5; i++ {
			a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(t, 200, "")
			a.pool.Exec(context.Background(), "UPDATE email_codes SET last_sent_at = now() - interval '1 minute' WHERE email = $1", email)
		}
		a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(t, 429, "OTP_SEND_LIMIT")
	})

	t.Run("a code works once", func(t *testing.T) {
		email := newEmail()
		a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(t, 200, "")
		code := a.outbox.code(t, email)
		a.call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": code}).expect(t, 200, "")
		a.call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": code}).expect(t, 400, "OTP_EXPIRED")
	})

	t.Run("five wrong guesses lock the code, even for the right one", func(t *testing.T) {
		email := newEmail()
		a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(t, 200, "")
		code := a.outbox.code(t, email)
		wrong := "000000"
		if code == wrong {
			wrong = "111111"
		}
		for i := 0; i < 5; i++ {
			a.call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": wrong}).expect(t, 400, "OTP_INVALID")
		}
		a.call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": code}).expect(t, 429, "OTP_LOCKED")
	})

	t.Run("an expired code is refused", func(t *testing.T) {
		email := newEmail()
		a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(t, 200, "")
		a.pool.Exec(context.Background(), "UPDATE email_codes SET expires_at = now() - interval '1 second' WHERE email = $1", email)
		a.call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": a.outbox.code(t, email)}).expect(t, 400, "OTP_EXPIRED")
	})

	t.Run("a code for one inbox doesn't work for another", func(t *testing.T) {
		first, second := newEmail(), newEmail()
		a.call("POST", "/auth/code", "", map[string]any{"email": first}).expect(t, 200, "")
		a.call("POST", "/auth/code", "", map[string]any{"email": second}).expect(t, 200, "")
		if a.outbox.code(t, first) != a.outbox.code(t, second) {
			a.call("POST", "/auth/code/verify", "", map[string]any{"email": second, "code": a.outbox.code(t, first)}).expect(t, 400, "OTP_INVALID")
		}
	})

	t.Run("the stored code is not the code", func(t *testing.T) {
		email := newEmail()
		a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(t, 200, "")
		var hash string
		a.pool.QueryRow(context.Background(), "SELECT code_hash FROM email_codes WHERE email = $1", email).Scan(&hash)
		if len(hash) != 64 {
			t.Fatalf("unexpected stored value %q", hash)
		}
		if hash == secure.HashToken(a.outbox.code(t, email)) {
			t.Fatal("the code is stored as a plain hash, which a million guesses would break")
		}
	})
}

func TestTokensThatAreNotAccessTokensAreRefused(t *testing.T) {
	a := newApp(t)
	email := newEmail()
	a.call("POST", "/auth/code", "", map[string]any{"email": email}).expect(t, 200, "")
	verified := a.call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": a.outbox.code(t, email)}).expect(t, 200, "")

	// A sign-up token proves an email, not an account.
	a.call("GET", "/me", verified.Data["signupToken"].(string), nil).expect(t, 401, "UNAUTHORIZED")
	a.call("GET", "/me", "", nil).expect(t, 401, "UNAUTHORIZED")

	// And an access token is not a sign-up token.
	ada := a.signUp("Ada")
	a.call("POST", "/auth/signup", "", map[string]any{"signupToken": ada.Access, "fullName": "Mallory"}).expect(t, 401, "SIGNUP_TOKEN_INVALID")
}

func TestRefreshRotatesAndDetectsAStolenToken(t *testing.T) {
	a := newApp(t)
	ada := a.signUp("Ada")

	refreshed := a.call("POST", "/auth/refresh", "", map[string]any{"refreshToken": ada.Refresh}).expect(t, 200, "")
	newAccess, newRefresh, sessionID := session(refreshed.Data)
	if sessionID != ada.SessionID || newRefresh == ada.Refresh {
		t.Fatal("refresh must keep the session and replace the refresh token")
	}
	if refreshed.Queries > 3 {
		t.Fatalf("refresh used %d queries", refreshed.Queries)
	}
	a.call("GET", "/me", newAccess, nil).expect(t, 200, "")

	// Reusing the old token straight away is a network race: refused, but
	// the session lives.
	a.call("POST", "/auth/refresh", "", map[string]any{"refreshToken": ada.Refresh}).expect(t, 401, "UNAUTHORIZED")
	a.call("GET", "/me", newAccess, nil).expect(t, 200, "")

	// Reusing it later means someone copied it: the whole session ends, for
	// the thief and the owner alike.
	a.pool.Exec(context.Background(), "UPDATE sessions SET rotated_at = now() - interval '1 minute' WHERE id = $1", ada.SessionID)
	a.call("POST", "/auth/refresh", "", map[string]any{"refreshToken": ada.Refresh}).expect(t, 401, "UNAUTHORIZED")
	a.call("GET", "/me", newAccess, nil).expect(t, 401, "UNAUTHORIZED")
	a.call("POST", "/auth/refresh", "", map[string]any{"refreshToken": newRefresh}).expect(t, 401, "UNAUTHORIZED")

	var reason string
	a.pool.QueryRow(context.Background(), "SELECT revoked_reason FROM sessions WHERE id = $1", ada.SessionID).Scan(&reason)
	if reason != "refresh_token_reuse" {
		t.Fatalf("revoked_reason = %q", reason)
	}
}

func TestSigningOutEndsAccessAtOnce(t *testing.T) {
	a := newApp(t)
	ada := a.signUp("Ada")

	a.call("GET", "/me", ada.Access, nil).expect(t, 200, "")
	a.call("POST", "/auth/signout", "", map[string]any{"refreshToken": ada.Refresh}).expect(t, 200, "")

	// The access token has minutes left on its clock and is refused anyway.
	a.call("GET", "/me", ada.Access, nil).expect(t, 401, "UNAUTHORIZED")
	a.call("POST", "/auth/refresh", "", map[string]any{"refreshToken": ada.Refresh}).expect(t, 401, "UNAUTHORIZED")
	// Signing out twice is fine.
	a.call("POST", "/auth/signout", "", map[string]any{"refreshToken": ada.Refresh}).expect(t, 200, "")
}

func TestSessionsBelongToTheirOwner(t *testing.T) {
	a := newApp(t)
	ada := a.signUp("Ada")
	mallory := a.signUp("Mallory")

	// A second device for Ada.
	a.pool.Exec(context.Background(), "DELETE FROM email_codes WHERE email = $1", ada.Email)
	a.call("POST", "/auth/code", "", map[string]any{"email": ada.Email}).expect(t, 200, "")
	second := a.call("POST", "/auth/code/verify", "", map[string]any{"email": ada.Email, "code": a.outbox.code(t, ada.Email)}).expect(t, 200, "")
	secondAccess, _, secondID := session(second.Data)

	listed := a.call("GET", "/sessions", ada.Access, nil).expect(t, 200, "")
	sessions := listed.Data["sessions"].([]any)
	if len(sessions) != 2 || listed.Queries != 1 {
		t.Fatalf("want 2 sessions in 1 query, got %d in %d", len(sessions), listed.Queries)
	}

	// Mallory can't end Ada's session, and can't tell it exists.
	a.call("DELETE", "/sessions/"+ada.SessionID, mallory.Access, nil).expect(t, 404, "NOT_FOUND")
	a.call("DELETE", "/sessions/not-a-uuid", mallory.Access, nil).expect(t, 404, "NOT_FOUND")
	a.call("GET", "/me", ada.Access, nil).expect(t, 200, "")

	// Mallory ending "all other sessions" touches only her own.
	a.call("POST", "/sessions/revoke-others", mallory.Access, nil).expect(t, 200, "")
	a.call("GET", "/me", ada.Access, nil).expect(t, 200, "")
	a.call("GET", "/me", secondAccess, nil).expect(t, 200, "")

	// Ada ends her other device.
	a.call("DELETE", "/sessions/"+secondID, ada.Access, nil).expect(t, 200, "")
	a.call("GET", "/me", secondAccess, nil).expect(t, 401, "UNAUTHORIZED")
	a.call("GET", "/me", ada.Access, nil).expect(t, 200, "")
}

func TestProfileUpdatesAreValidatedAndScoped(t *testing.T) {
	a := newApp(t)
	ada := a.signUp("Ada")
	bola := a.signUp("Bola")
	handle := "ada." + strings.ToLower(newEmail()[5:13])

	available := a.call("GET", "/handles/"+handle, ada.Access, nil).expect(t, 200, "")
	if available.Data["available"] != true {
		t.Fatalf("a fresh handle should be available: %v", available.Data)
	}

	updated := a.call("PATCH", "/me", ada.Access, map[string]any{"handle": "@" + strings.ToUpper(handle), "bio": "  Lagos nights  ", "city": "Lagos"}).expect(t, 200, "")
	user := updated.Data["user"].(map[string]any)
	if user["handle"] != handle || user["bio"] != "Lagos nights" || user["fullName"] != "Ada" {
		t.Fatalf("unexpected profile: %v", user)
	}
	if updated.Queries != 1 {
		t.Fatalf("PATCH /me used %d queries; it needs 1", updated.Queries)
	}

	taken := a.call("GET", "/handles/"+handle, bola.Access, nil).expect(t, 200, "")
	if taken.Data["available"] != false {
		t.Fatal("a taken handle must not be available")
	}
	a.call("PATCH", "/me", bola.Access, map[string]any{"handle": handle}).expect(t, 409, "HANDLE_TAKEN")
	// Case can't be used to take someone's handle either.
	a.call("PATCH", "/me", bola.Access, map[string]any{"handle": strings.ToUpper(handle)}).expect(t, 409, "HANDLE_TAKEN")

	for label, body := range map[string]map[string]any{
		"reserved handle":           {"handle": "admin"},
		"handle with a bad symbol":  {"handle": "ada!"},
		"handle ending in a dot":    {"handle": "ada."},
		"picture on another server": {"avatarUrl": "https://evil.example/a.png"},
		"picture over http":         {"avatarUrl": "http://res.cloudinary.com/vera/a.png"},
		"empty name":                {"fullName": "   "},
		"bio too long":              {"bio": strings.Repeat("x", 281)},
	} {
		if got := a.call("PATCH", "/me", bola.Access, body); got.Status != 400 && got.Status != 409 {
			t.Errorf("%s: got %d %s", label, got.Status, got.Code)
		}
	}

	// Fields a client must never set are rejected, not ignored.
	for _, field := range []string{"isAdmin", "email", "id"} {
		a.call("PATCH", "/me", bola.Access, map[string]any{field: "x"}).expect(t, 400, "UNKNOWN_FIELD")
	}
	var isAdmin bool
	a.pool.QueryRow(context.Background(), "SELECT is_admin FROM users WHERE id = $1", bola.UserID).Scan(&isAdmin)
	if isAdmin {
		t.Fatal("a client made itself an admin")
	}
}

func TestSignInIsRateLimitedPerCaller(t *testing.T) {
	a := newApp(t)
	var last response
	for i := 0; i < 31; i++ {
		last = a.call("POST", "/auth/code/verify", "", map[string]any{"email": newEmail(), "code": "123456"})
	}
	last.expect(t, 429, "RATE_LIMITED")
}

func TestSensitiveActionsAreAudited(t *testing.T) {
	a := newApp(t)
	ada := a.signUp("Ada")
	a.call("POST", "/auth/signout", "", map[string]any{"refreshToken": ada.Refresh}).expect(t, 200, "")

	rows, err := a.pool.Query(context.Background(), "SELECT action FROM audit_log WHERE actor_id = $1 ORDER BY id", ada.UserID)
	if err != nil {
		t.Fatal(err)
	}
	actions, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	if fmt.Sprint(actions) != "[user.created session.revoked]" {
		t.Fatalf("audit trail = %v", actions)
	}
}
