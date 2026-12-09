//go:build integration

// Package testapp runs the API against the local database for integration
// tests (make up && make migrate first).
package testapp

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
	"github.com/use-vera/backend/internal/discovery"
	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/identity"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/people"
	"github.com/use-vera/backend/internal/ratelimit"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/server"
)

// outbox stands in for the job queue and keeps the emails "sent".
type Outbox struct {
	mu       sync.Mutex
	messages map[string]mail.Message
}

func (o *Outbox) EnqueueEmail(_ context.Context, _ pgx.Tx, message mail.Message) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.messages[message.To] = message
	return nil
}

var codePattern = regexp.MustCompile(`\b\d{6}\b`)

func (o *Outbox) Code(t *testing.T, email string) string {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	message, ok := o.messages[email]
	if !ok {
		t.Fatalf("no email was queued for %s", email)
	}
	return codePattern.FindString(message.Text)
}

// App is the whole API wired to the local Postgres, with Redis faked and
// emails caught in Outbox.
type App struct {
	t       *testing.T
	handler http.Handler
	Pool    *pgxpool.Pool
	Outbox  *Outbox
	Tokens  *auth.Tokens
}

func New(t *testing.T) *App {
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
	box := &Outbox{messages: map[string]mail.Message{}}

	eventsService := events.NewService(pool, 500)
	service, err := identity.NewService(identity.Options{
		Pool: pool, Tokens: tokens, Cipher: cipher, FieldKey: fieldKey,
		Emails: box, Revocations: revocations, RefreshTTL: 30 * 24 * time.Hour,
		DeletionBlockers: []identity.DeletionBlockers{eventsService.HostingBlocker},
	})
	if err != nil {
		t.Fatal(err)
	}
	limiter := ratelimit.New(cache)
	handlers := identity.NewHandlers(service, tokens, revocations, limiter)
	peopleService := people.NewService(pool)
	peopleHandlers := people.NewHandlers(peopleService, tokens, revocations, limiter)
	eventsHandlers := events.NewHandlers(eventsService, tokens, revocations, limiter)
	discoveryHandlers := discovery.NewHandlers(discovery.NewService(pool, peopleService), tokens, revocations, limiter)

	return &App{
		t: t, Pool: pool, Outbox: box, Tokens: tokens,
		handler: server.NewRouter(server.Deps{
			Config: &config.Config{Env: config.Test, MaxBodyBytes: 1 << 20, SlowRequest: time.Minute, MaxQueries: 3, MaxWriteQueries: 8},
			Routes: []func(chi.Router){handlers.Routes, peopleHandlers.Routes, eventsHandlers.Routes, discoveryHandlers.Routes},
		}),
	}
}

type Response struct {
	Status  int
	Code    string
	Message string
	Data    map[string]any
	Queries int
	Header  http.Header
}

var queriesPattern = regexp.MustCompile(`desc="(\d+) queries"`)

// Call sends one request to /v2+path and decodes the envelope.
func (a *App) Call(method, path, token string, body any) Response {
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
	return Response{Status: recorder.Code, Code: envelope.Code, Message: envelope.Message, Data: envelope.Data, Queries: queries, Header: recorder.Header()}
}

func (r Response) Expect(t *testing.T, status int, code string) Response {
	t.Helper()
	if r.Status != status || r.Code != code {
		t.Fatalf("got %d %q (%s), want %d %q", r.Status, r.Code, r.Message, status, code)
	}
	return r
}

func NewEmail() string {
	token, _ := secure.RandomCode(8)
	return fmt.Sprintf("test-%s@example.com", strings.ToLower(token))
}

type SignedIn struct {
	Email, UserID, SessionID, Access, Refresh string
}

func Session(data map[string]any) (access, refresh, id string) {
	s := data["session"].(map[string]any)
	return s["accessToken"].(string), s["refreshToken"].(string), s["sessionId"].(string)
}

// SignUp takes a brand-new email through the whole flow.
func (a *App) SignUp(name string) SignedIn {
	a.t.Helper()
	email := NewEmail()
	a.Call("POST", "/auth/code", "", map[string]any{"email": email}).Expect(a.t, 200, "")
	verified := a.Call("POST", "/auth/code/verify", "", map[string]any{"email": email, "code": a.Outbox.Code(a.t, email)}).Expect(a.t, 200, "")
	if verified.Data["status"] != "needs_profile" {
		a.t.Fatalf("a new email should need a profile, got %v", verified.Data)
	}
	created := a.Call("POST", "/auth/signup", "", map[string]any{
		"signupToken": verified.Data["signupToken"], "fullName": name, "phoneNumber": "+234 801 234 5678",
		"device": map[string]any{"name": "Test iPhone", "platform": "ios", "appVersion": "2.0.0"},
	}).Expect(a.t, 201, "")
	access, refresh, id := Session(created.Data)
	return SignedIn{Email: email, UserID: created.Data["user"].(map[string]any)["id"].(string), SessionID: id, Access: access, Refresh: refresh}
}

// Last is the latest email queued to an address.
func (o *Outbox) Last(t *testing.T, email string) mail.Message {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	message, ok := o.messages[email]
	if !ok {
		t.Fatalf("no email was queued for %s", email)
	}
	return message
}

// SetHandle gives a signed-in person a fresh, unique handle and returns it.
func (a *App) SetHandle(person SignedIn) string {
	a.t.Helper()
	token, _ := secure.RandomCode(10)
	handle := "u_" + strings.ToLower(token)
	a.Call("PATCH", "/me", person.Access, map[string]any{"handle": handle}).Expect(a.t, 200, "")
	return handle
}

// Forget drops what was queued to an address, so a test can check nothing new arrives.
func (o *Outbox) Forget(email string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.messages, email)
}

func (o *Outbox) Has(email string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.messages[email]
	return ok
}
