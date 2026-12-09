package notify

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
)

var uuidLike = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type Handlers struct {
	service  *Service
	tokens   *auth.Tokens
	sessions auth.SessionChecker
}

func NewHandlers(service *Service, tokens *auth.Tokens, sessions auth.SessionChecker) *Handlers {
	return &Handlers{service: service, tokens: tokens, sessions: sessions}
}

func (h *Handlers) Routes(router chi.Router) {
	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))
		r.Get("/me/notifications", h.inbox)
		r.Post("/me/notifications/read-all", h.readAll)
		r.Post("/me/notifications/{notificationID}/read", h.read)
	})
}

func principal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
	}
	return p, ok
}

func (h *Handlers) inbox(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	limit := int32(20)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || value < 1 || value > 50 {
			httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "limit must be between 1 and 50."))
			return
		}
		limit = int32(value)
	}
	page, err := h.service.Inbox(r.Context(), p, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) read(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "notificationID")
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, apierr.NotFound("That notification doesn't exist."))
		return
	}
	unread, err := h.service.MarkRead(r.Context(), p, strings.ToLower(id))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]int32{"unreadCount": unread})
}

func (h *Handlers) readAll(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	if err := h.service.MarkAllRead(r.Context(), p); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]int32{"unreadCount": 0})
}
