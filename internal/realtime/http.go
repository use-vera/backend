package realtime

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
	"github.com/use-vera/backend/internal/realtime/realtimedb"
	"github.com/use-vera/backend/internal/secure"
)

// A ticket is how a socket proves who it is. Browsers can't put an
// Authorization header on a WebSocket, and a long-lived access token
// mustn't sit in a URL where proxies log it. So the app trades its access
// token (checked exactly like any request) for a ticket that works once,
// for 30 seconds, and opens the socket with that.
const ticketTTL = 30 * time.Second

var (
	limitTickets = ratelimit.Rule{Name: "realtime_ticket", Max: 30, Per: time.Minute}
	limitConnect = ratelimit.Rule{Name: "realtime_connect", Max: 120, Per: time.Minute}

	errBadTicket = apierr.Unauthorized("That realtime ticket isn't valid. Ask for a new one.")
)

type Handlers struct {
	hub      *Hub
	queries  *realtimedb.Queries
	redis    redis.Cmdable
	tokens   *auth.Tokens
	sessions auth.SessionChecker
	limiter  *ratelimit.Limiter
	origins  []string
	// ctx ends the sockets' own loops when the process stops; a request's
	// context isn't used because sockets outlive the request.
	ctx context.Context
}

// NewHandlers serves the socket. allowedOrigins are the web origins (as in
// CORS_ORIGINS) whose pages may open one; apps send no Origin and are
// identified by their ticket alone.
func NewHandlers(ctx context.Context, hub *Hub, pool *pgxpool.Pool, cache redis.Cmdable, tokens *auth.Tokens, sessions auth.SessionChecker, limiter *ratelimit.Limiter, allowedOrigins []string) *Handlers {
	return &Handlers{
		hub: hub, queries: realtimedb.New(pool), redis: cache, tokens: tokens, sessions: sessions,
		limiter: limiter, origins: originHosts(allowedOrigins), ctx: ctx,
	}
}

// originHosts turns "https://vera.app" into the "vera.app" the WebSocket
// origin check compares against.
func originHosts(origins []string) []string {
	hosts := make([]string, 0, len(origins))
	for _, origin := range origins {
		if parsed, err := url.Parse(origin); err == nil && parsed.Host != "" {
			hosts = append(hosts, parsed.Host)
		}
	}
	return hosts
}

func (h *Handlers) Routes(router chi.Router) {
	router.With(auth.Require(h.tokens, h.sessions), h.limiter.Middleware(limitTickets, principalKey)).
		Post("/realtime/ticket", h.ticket)
	router.With(h.limiter.Middleware(limitConnect, addressKey)).Get("/realtime", h.connect)
}

func principalKey(r *http.Request) string {
	principal, _ := auth.From(r.Context())
	return principal.UserID
}

func addressKey(r *http.Request) string { return httpx.ClientIP(r.Context()) }

func ticketKey(ticket string) string { return "realtime:ticket:" + secure.HashToken(ticket) }

func (h *Handlers) ticket(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
		return
	}
	ticket, err := secure.RandomToken(32)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	// Only the hash is stored, like every other secret token.
	if err := h.redis.Set(r.Context(), ticketKey(ticket), principal.UserID+"|"+principal.SessionID, ticketTTL).Err(); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"ticket": ticket, "expiresAt": time.Now().Add(ticketTTL).UTC(), "path": "/v2/realtime",
	})
}

func (h *Handlers) connect(w http.ResponseWriter, r *http.Request) {
	ticket := r.URL.Query().Get("ticket")
	if ticket == "" || len(ticket) > 100 {
		httpx.Error(w, r, errBadTicket)
		return
	}
	// GETDEL: a ticket opens one socket, even if two requests race with it.
	owner, err := h.redis.GetDel(r.Context(), ticketKey(ticket)).Result()
	if errors.Is(err, redis.Nil) {
		httpx.Error(w, r, errBadTicket)
		return
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	userID, sessionID, found := strings.Cut(owner, "|")
	if !found {
		httpx.Error(w, r, errBadTicket)
		return
	}
	state, err := h.queries.SocketState(r.Context(), realtimedb.SocketStateParams{SessionID: sessionID, UserID: userID})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if !state.Live {
		httpx.Error(w, r, errBadTicket)
		return
	}

	// The HTTP server's read and write timeouts are deadlines on the
	// connection, and would cut a socket off after seconds. Go's server
	// clears them on hijack today, but only documents that a hijacked
	// connection "may" still carry them, so clear them here too. The
	// socket's own pings and write timeouts take over.
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Time{}); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := controller.SetWriteDeadline(time.Time{}); err != nil {
		httpx.Error(w, r, err)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: h.origins})
	if err != nil {
		// Accept has already answered the request.
		slog.Debug("realtime: refused an upgrade", "error", err)
		return
	}
	conn.SetReadLimit(maxIncoming)

	c := &client{
		hub: h.hub, conn: conn, userID: userID, sessionID: sessionID,
		send: make(chan []byte, sendBuffer), topics: map[string]struct{}{}, done: make(chan struct{}),
	}
	c.setBlocked(state.Blocked)
	if !h.hub.add(c) {
		conn.Close(closeTooMany, "Too many open connections.")
		return
	}
	c.serve(h.ctx, h.queries)
}
