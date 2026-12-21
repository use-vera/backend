//go:build integration

// Package testapp runs the API against the local database for integration
// tests (make up && make migrate-test first).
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/use-vera/backend/internal/admin"
	"github.com/use-vera/backend/internal/assistant"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/config"
	"github.com/use-vera/backend/internal/db"
	"github.com/use-vera/backend/internal/discovery"
	"github.com/use-vera/backend/internal/door"
	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/featured"
	"github.com/use-vera/backend/internal/feed"
	"github.com/use-vera/backend/internal/identity"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/messaging"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/pages"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/people"
	"github.com/use-vera/backend/internal/ratelimit"
	"github.com/use-vera/backend/internal/realtime"
	"github.com/use-vera/backend/internal/safety"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/server"
	"github.com/use-vera/backend/internal/tickets"
	"github.com/use-vera/backend/internal/together"
	"github.com/use-vera/backend/internal/uploads"
	"github.com/use-vera/backend/internal/vendors"
	"github.com/use-vera/backend/internal/wallet"
)

// EnqueueEmails keeps each of a batch of emails.
func (o *Outbox) EnqueueEmails(ctx context.Context, tx pgx.Tx, messages []mail.Message) error {
	for _, message := range messages {
		o.EnqueueEmail(ctx, tx, message)
	}
	return nil
}

// outbox stands in for the job queue and keeps the emails "sent".
type Outbox struct {
	mu       sync.Mutex
	messages map[string]mail.Message
	pushes   []string
	alerts   []string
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

	attended *attendance
	// Paystack is a fake Paystack the tickets service talks to.
	Paystack *FakePaystack
	Tickets  *tickets.Service
	Events   *events.Service
	Wallet   *wallet.Service
	Featured *featured.Service
	Vendors  *vendors.Service
	// Hub serves sockets; Serve starts a real server to open them against.
	Hub *realtime.Hub
	// Cloudinary stands in for Cloudinary: uploads land in it.
	Cloudinary *FakeCloudinary
	Feed       *feed.Service
	Together   *together.Service
	// Model is the assistant's scripted model.
	Model   *FakeModel
	Safety  *safety.Service
	Uploads *uploads.Service
	// Notify sends notifications; Expo catches their pushes.
	Notify *notify.Service
	Expo   *FakeExpo
	// TicketPublicKey checks barcodes, as a door scanner would.
	TicketPublicKey ed25519.PublicKey
}

func New(t *testing.T) *App {
	t.Helper()
	// Tests have their own database (make migrate-test), so a run never
	// leaves users and events in the one the app uses.
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://vera:vera@localhost:5544/vera_test?sslmode=disable"
	}
	pool, err := db.Open(context.Background(), db.Options{URL: url, MaxConns: 8, StatementTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("opening the test database (run `make up && make migrate-test`): %v", err)
	}
	t.Cleanup(pool.Close)

	cache := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { cache.Close() })

	fieldKey := make([]byte, 32)
	rand.Read(fieldKey)
	cipher, _ := secure.NewFieldCipher(fieldKey)
	_, private, _ := ed25519.GenerateKey(rand.Reader)
	_, ticketKey, _ := ed25519.GenerateKey(rand.Reader)
	tokens := auth.NewTokens(private, 15*time.Minute)
	revocations := identity.NewRevocations(cache, 15*time.Minute)
	box := &Outbox{messages: map[string]mail.Message{}}

	expo := newFakeExpo(t)
	notifyService := notify.NewService(pool, box, realtime.NewPublisher(), cipher, notify.NewExpo(expo.server.URL, ""))
	eventsService := events.NewService(pool, events.Fees{Bps: 500, FlatKobo: 10000})
	eventsService.SetNotifier(notifyService)
	fake := newFakePaystack(t)
	paystackClient := paystack.New(fakePaystackSecret, fake.server.URL)
	walletService, err := wallet.NewService(wallet.Options{
		Pool: pool, Paystack: paystackClient, Emails: box, PayoutFeeMultiple: 3, SettleAfter: 24 * time.Hour, PayoutHold: 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	gateway := payments.NewGateway(paystackClient, pool, cipher, true)
	featuredService := featured.NewService(pool, gateway, []string{"vera://checkout/done"})
	featuredService.SetTeam(featured.Team{Notifier: notifyService, Emails: box, AdminURL: "https://admin.example.com"})
	vendorsService := vendors.NewService(vendors.Options{Pool: pool, Paystack: gateway, Notifier: notifyService, Emails: box, ReturnURLs: []string{"vera://checkout/done"}})
	var togetherService *together.Service
	ticketsService, err := tickets.NewService(tickets.Options{
		Pool: pool, Paystack: gateway,
		TicketKey: ticketKey, ReturnURLs: []string{"vera://checkout/done", "https://vera.tickets/checkout/done"},
		Emails: box, Notifier: notifyService, Transfers: walletService.TransferWebhook,
		Featured: featuredService.Confirm, FeaturedPrefix: featured.ReferencePrefix,
		Stalls: vendorsService.Confirm, StallsPrefix: vendors.ReferencePrefix,
		StallOrders: vendorsService.ConfirmOrder, StallOrdersPrefix: vendors.OrderReferencePrefix,
		Together:       func(ctx context.Context, txn paystack.Transaction) error { return togetherService.Confirm(ctx, txn) },
		TogetherPrefix: together.ReferencePrefix,
	})
	if err != nil {
		t.Fatal(err)
	}
	attended := &attendance{dates: map[string]string{}, fallback: ticketsService.Attendance}
	eventsService.SetAttendance(attended.check)
	service, err := identity.NewService(identity.Options{
		Pool: pool, Tokens: tokens, Cipher: cipher, FieldKey: fieldKey,
		Emails: box, Revocations: revocations, RefreshTTL: 30 * 24 * time.Hour,
		DeletionBlockers: []identity.DeletionBlockers{eventsService.HostingBlocker, ticketsService.DeletionBlockers},
	})
	if err != nil {
		t.Fatal(err)
	}
	togetherService = together.NewService(together.Options{
		Pool: pool, Paystack: gateway, Tickets: ticketsService, Notifier: notifyService, ReturnURLs: []string{"vera://checkout/done"},
	})
	walletService.SetCodes(service)
	limiter := ratelimit.New(cache)
	paymentsHandlers := payments.NewHandlers(gateway, tokens, revocations, limiter)
	togetherHandlers := together.NewHandlers(togetherService, tokens, revocations, limiter)
	handlers := identity.NewHandlers(service, tokens, revocations, limiter)
	notifyHandlers := notify.NewHandlers(notifyService, tokens, revocations)
	peopleService := people.NewService(pool, notifyService)
	peopleHandlers := people.NewHandlers(peopleService, tokens, revocations, limiter)
	eventsHandlers := events.NewHandlers(eventsService, tokens, revocations, limiter)
	pagesHandlers := pages.NewHandlers(pages.NewService(pool, eventsService), tokens, revocations, limiter)
	ticketsHandlers := tickets.NewHandlers(ticketsService, tokens, revocations, limiter)
	doorHandlers := door.NewHandlers(door.NewService(pool, ticketKey), tokens, revocations, limiter)
	walletHandlers := wallet.NewHandlers(walletService, tokens, revocations, limiter)
	guard := admin.NewGuard(pool, tokens, revocations)
	featuredHandlers := featured.NewHandlers(featuredService, tokens, revocations, limiter)
	vendorsHandlers := vendors.NewHandlers(vendorsService, tokens, revocations, limiter)
	hubCtx, stopHub := context.WithCancel(context.Background())
	t.Cleanup(stopHub)
	hub := realtime.NewHub(pool)
	hub.SessionCheckEvery = 200 * time.Millisecond
	messagingService := messaging.NewService(pool, notifyService, realtime.NewPublisher())
	messagingHandlers := messaging.NewHandlers(messagingService, tokens, revocations, limiter)
	hub.Authorize("conversation", messagingService.MayFollow)
	hub.Authorize("event", messagingService.MayFollowEvent)
	cloudinary := newFakeCloudinary(t)
	uploadsService := uploads.NewService(pool, uploads.NewCloudinary("vera-test", "test-key", fakeCloudinarySecret, cloudinary.server.URL))
	featuredService.SetUploads(uploadsService)
	uploadsHandlers := uploads.NewHandlers(uploadsService, tokens, revocations, limiter)
	feedService := feed.NewService(pool, uploadsService, notifyService, realtime.NewPublisher())
	feedHandlers := feed.NewHandlers(feedService, tokens, revocations, limiter)
	go hub.Run(hubCtx)
	realtimeHandlers := realtime.NewHandlers(hubCtx, hub, pool, cache, tokens, revocations, limiter, []string{"https://vera.app"})
	safetyService := safety.NewService(pool, box, notifyService, realtime.NewPublisher())
	safetyHandlers := safety.NewHandlers(safetyService, tokens, revocations, limiter)
	hub.Authorize("safety", safetyService.MayFollow)
	model := &FakeModel{}
	assistantHandlers := assistant.NewHandlers(assistant.NewService(pool, model, nil, AssistantDailyLimit), tokens, revocations, limiter)
	discoveryHandlers := discovery.NewHandlers(discovery.NewService(pool, peopleService), tokens, revocations, limiter)

	return &App{
		t: t, Pool: pool, Outbox: box, Tokens: tokens, attended: attended, Paystack: fake, Tickets: ticketsService, Events: eventsService, Wallet: walletService, Featured: featuredService, Vendors: vendorsService,
		Notify: notifyService, Expo: expo, Hub: hub, Cloudinary: cloudinary, Feed: feedService, Together: togetherService, Model: model, Safety: safetyService, Uploads: uploadsService,
		TicketPublicKey: ticketKey.Public().(ed25519.PublicKey),
		handler: server.NewRouter(server.Deps{
			// One proxy hop, so a test can say which network a request comes from
			// with X-Forwarded-For; without the header it's the test client's address.
			Config: &config.Config{Env: config.Test, MaxBodyBytes: 1 << 20, SlowRequest: time.Minute, MaxQueries: 3, MaxWriteQueries: 8, TrustedProxyHops: 1},
			Routes: []func(chi.Router){handlers.Routes, peopleHandlers.Routes, eventsHandlers.Routes, discoveryHandlers.Routes, pagesHandlers.Routes, ticketsHandlers.Routes, doorHandlers.Routes, walletHandlers.Routes, featuredHandlers.Routes, guard.Routes, featuredHandlers.TeamRoutes(guard), notifyHandlers.Routes, realtimeHandlers.Routes, messagingHandlers.Routes, uploadsHandlers.Routes, feedHandlers.Routes, togetherHandlers.Routes, assistantHandlers.Routes, safetyHandlers.Routes, vendorsHandlers.Routes, paymentsHandlers.Routes},
		}),
	}
}

type Response struct {
	Status  int
	Code    string
	Message string
	Data    map[string]any
	// Details is extra about an error, when it's an object.
	Details map[string]any
	Queries int
	Header  http.Header
}

var queriesPattern = regexp.MustCompile(`desc="(\d+) queries"`)

// Call sends one request to /v2+path and decodes the envelope.
func (a *App) Call(method, path, token string, body any) Response {
	a.t.Helper()
	return a.callFrom("", method, path, token, body)
}

// callFrom is Call from a given client address ("" for the default).
func (a *App) callFrom(address, method, path, token string, body any) Response {
	a.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, "/v2"+path, reader)
	if address != "" {
		request.RemoteAddr = address
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	a.handler.ServeHTTP(recorder, request)

	var envelope struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Data    map[string]any  `json:"data"`
		Details json.RawMessage `json:"details"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		a.t.Fatalf("%s %s: response is not JSON: %s", method, path, recorder.Body.String())
	}
	queries := -1
	if match := queriesPattern.FindStringSubmatch(recorder.Header().Get("Server-Timing")); match != nil {
		queries, _ = strconv.Atoi(match[1])
	}
	var details map[string]any
	_ = json.Unmarshal(envelope.Details, &details) // not always an object
	return Response{Details: details, Status: recorder.Code, Code: envelope.Code, Message: envelope.Message, Data: envelope.Data, Queries: queries, Header: recorder.Header()}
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
	return a.SignUpAs(name, NewEmail())
}

// SignUpAs signs up with a given (new) email address.
func (a *App) SignUpAs(name, email string) SignedIn {
	a.t.Helper()
	// Each person signs up from their own phone, so many sign-ups in one
	// test don't trip the per-address limits.
	signups := addressCounter.Add(1)
	address := fmt.Sprintf("10.%d.%d.%d:4000", (signups>>16)&255, (signups>>8)&255, signups&255)
	a.callFrom(address, "POST", "/auth/code", "", map[string]any{"email": email}).Expect(a.t, 200, "")
	verified := a.callFrom(address, "POST", "/auth/code/verify", "", map[string]any{"email": email, "code": a.Outbox.Code(a.t, email)}).Expect(a.t, 200, "")
	if verified.Data["status"] != "needs_profile" {
		a.t.Fatalf("a new email should need a profile, got %v", verified.Data)
	}
	created := a.callFrom(address, "POST", "/auth/signup", "", map[string]any{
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

// attendance stands in for tickets and the door until they exist.
type attendance struct {
	mu       sync.Mutex
	dates    map[string]string // user/event -> date attended
	fallback func(ctx context.Context, userID, eventID string) (string, bool, error)
}

func (a *attendance) check(ctx context.Context, userID, eventID string) (string, bool, error) {
	a.mu.Lock()
	date, ok := a.dates[userID+"/"+eventID]
	a.mu.Unlock()
	if ok {
		return date, true, nil
	}
	return a.fallback(ctx, userID, eventID)
}

// Attend records that someone went to a date of an event.
func (a *App) Attend(userID, eventID, dateID string) {
	a.attended.mu.Lock()
	defer a.attended.mu.Unlock()
	a.attended.dates[userID+"/"+eventID] = dateID
}

// Download fetches something that isn't JSON (a CSV export) and returns
// its status, headers and body.
func (a *App) Download(path, token string) (int, http.Header, string) {
	a.t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/v2"+path, nil)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	a.handler.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Header(), recorder.Body.String()
}

// Raw sends a request with a body as-is and extra headers, for webhooks.
func (a *App) Raw(method, path string, body []byte, headers map[string]string) Response {
	a.t.Helper()
	request := httptest.NewRequest(method, "/v2"+path, bytes.NewReader(body))
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	a.handler.ServeHTTP(recorder, request)
	var envelope struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	json.Unmarshal(recorder.Body.Bytes(), &envelope)
	queries := -1
	if match := queriesPattern.FindStringSubmatch(recorder.Header().Get("Server-Timing")); match != nil {
		queries, _ = strconv.Atoi(match[1])
	}
	return Response{Status: recorder.Code, Code: envelope.Code, Message: envelope.Message, Data: envelope.Data, Queries: queries, Header: recorder.Header()}
}

// CallWith is Call with extra headers.
func (a *App) CallWith(method, path, token string, body any, headers map[string]string) Response {
	a.t.Helper()
	encoded, _ := json.Marshal(body)
	all := map[string]string{"Content-Type": "application/json"}
	for key, value := range headers {
		all[key] = value
	}
	if token != "" {
		all["Authorization"] = "Bearer " + token
	}
	return a.Raw(method, path, encoded, all)
}

var addressCounter atomic.Int64

// Serve runs the API on a real local server, for tests that open sockets,
// with the read and write timeouts production servers have.
// It waits until the hub is hearing published events.
func (a *App) Serve() string {
	a.t.Helper()
	server := httptest.NewUnstartedServer(a.handler)
	// Far tighter than production's 15 and 30 seconds, so a socket that
	// didn't clear the server's deadlines fails quickly here.
	server.Config.ReadTimeout = time.Second
	server.Config.WriteTimeout = time.Second
	server.Start()
	a.t.Cleanup(server.Close)
	select {
	case <-a.Hub.Listening():
	case <-time.After(5 * time.Second):
		a.t.Fatal("the realtime hub never started listening")
	}
	return server.URL
}
