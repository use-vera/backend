package messaging

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
)

var (
	// Generous for a fast conversation, low enough to stop a flood.
	limitSend  = ratelimit.Rule{Name: "message_send", Max: 60, Per: time.Minute}
	limitStart = ratelimit.Rule{Name: "conversation_start", Max: 60, Per: time.Hour}
	limitEdit  = ratelimit.Rule{Name: "message_edit", Max: 60, Per: time.Minute}

	uuidLike     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	clientIDLike = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type Handlers struct {
	service  *Service
	tokens   *auth.Tokens
	sessions auth.SessionChecker
	limiter  *ratelimit.Limiter
}

func NewHandlers(service *Service, tokens *auth.Tokens, sessions auth.SessionChecker, limiter *ratelimit.Limiter) *Handlers {
	return &Handlers{service: service, tokens: tokens, sessions: sessions, limiter: limiter}
}

func (h *Handlers) Routes(router chi.Router) {
	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))
		r.Get("/conversations", h.list)
		r.Get("/conversations/unread", h.unread)
		r.With(h.limiter.Middleware(limitStart, principalKey)).Post("/conversations/direct", h.startDirect)
		r.Get("/conversations/{conversationID}", h.thread)
		r.Patch("/conversations/{conversationID}", h.update)
		r.Post("/conversations/{conversationID}/read", h.read)
		r.With(h.limiter.Middleware(limitSend, principalKey)).Post("/conversations/{conversationID}/messages", h.send)
		r.With(h.limiter.Middleware(limitEdit, principalKey)).Patch("/conversations/{conversationID}/messages/{messageID}", h.edit)
		r.With(h.limiter.Middleware(limitEdit, principalKey)).Delete("/conversations/{conversationID}/messages/{messageID}", h.unsend)
	})
}

func principalKey(r *http.Request) string {
	principal, _ := auth.From(r.Context())
	return principal.UserID
}

func principal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
	}
	return p, ok
}

// pathID reads an id from the path; anything that isn't one is "not found"
// without touching the database.
func pathID(w http.ResponseWriter, r *http.Request, name string, notFound error) (string, bool) {
	id := chi.URLParam(r, name)
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, notFound)
		return "", false
	}
	return strings.ToLower(id), true
}

func limitParam(r *http.Request, fallback, max int32) (int32, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || value < 1 || value > int64(max) {
		return 0, apierr.BadRequest("VALIDATION_FAILED", "limit must be between 1 and "+strconv.Itoa(int(max))+".")
	}
	return int32(value), nil
}

func (h *Handlers) list(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	limit, err := limitParam(r, 20, 50)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	if len([]rune(search)) > 60 || strings.ContainsRune(search, 0) {
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "That search is too long."))
		return
	}
	list, err := h.service.List(r.Context(), p, search, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, list)
}

func (h *Handlers) unread(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	summary, err := h.service.Unread(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, summary)
}

func (h *Handlers) startDirect(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		UserID string `json:"userId"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	userID := strings.ToLower(strings.TrimSpace(body.UserID))
	if !uuidLike.MatchString(userID) {
		httpx.Error(w, r, errUserNotFound)
		return
	}
	id, err := h.service.StartDirect(r.Context(), p, userID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	thread, err := h.service.Thread(r.Context(), p, id, "", 30)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, thread)
}

func (h *Handlers) thread(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "conversationID", errConversationNotFound)
	if !ok {
		return
	}
	limit, err := limitParam(r, 30, 60)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	thread, err := h.service.Thread(r.Context(), p, id, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, thread)
}

func (h *Handlers) update(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "conversationID", errConversationNotFound)
	if !ok {
		return
	}
	var body struct {
		Muted *bool `json:"muted"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if body.Muted == nil {
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "Say whether the conversation is muted.").WithDetails(map[string]string{"field": "muted"}))
		return
	}
	if err := h.service.Mute(r.Context(), p, id, *body.Muted); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"muted": *body.Muted})
}

func (h *Handlers) read(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "conversationID", errConversationNotFound)
	if !ok {
		return
	}
	if err := h.service.Read(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]int{"unreadCount": 0})
}

func (h *Handlers) send(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "conversationID", errConversationNotFound)
	if !ok {
		return
	}
	var body struct {
		Body      string `json:"body"`
		EventID   string `json:"eventId"`
		ReplyToID string `json:"replyToId"`
		ClientID  string `json:"clientId"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	for field, value := range map[string]string{"eventId": body.EventID, "replyToId": body.ReplyToID} {
		if value != "" && !uuidLike.MatchString(value) {
			httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", field+" isn't a valid id.").WithDetails(map[string]string{"field": field}))
			return
		}
	}
	if body.ClientID != "" && !clientIDLike.MatchString(body.ClientID) {
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "clientId is 1 to 64 letters, digits, - or _.").WithDetails(map[string]string{"field": "clientId"}))
		return
	}
	message, repeated, err := h.service.Send(r.Context(), p, id, SendInput{
		Body: body.Body, EventID: strings.ToLower(body.EventID), ReplyToID: strings.ToLower(body.ReplyToID), ClientID: body.ClientID,
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	status := http.StatusCreated
	if repeated {
		status = http.StatusOK
	}
	httpx.JSON(w, status, map[string]any{"message": message})
}

func (h *Handlers) edit(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	conversationID, ok := pathID(w, r, "conversationID", errConversationNotFound)
	if !ok {
		return
	}
	messageID, ok := pathID(w, r, "messageID", errMessageNotFound)
	if !ok {
		return
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	message, err := h.service.Edit(r.Context(), p, conversationID, messageID, body.Body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"message": message})
}

func (h *Handlers) unsend(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	conversationID, ok := pathID(w, r, "conversationID", errConversationNotFound)
	if !ok {
		return
	}
	messageID, ok := pathID(w, r, "messageID", errMessageNotFound)
	if !ok {
		return
	}
	message, err := h.service.Unsend(r.Context(), p, conversationID, messageID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"message": message})
}
