package pages

import (
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
)

var (
	limitPublicRead = ratelimit.Rule{Name: "public_read", Max: 6000, Per: time.Minute} // per address; see identity for why it is high
	limitSave       = ratelimit.Rule{Name: "page_save", Max: 600, Per: time.Hour}

	uuidLike = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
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
	router.With(h.limiter.ByIP(limitPublicRead), auth.Optional(h.tokens, h.sessions)).Get("/pages/{slug}", h.public)

	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))
		r.Get("/events/{eventID}/page", h.editor)
		r.Get("/events/{eventID}/page/slug", h.checkSlug)
		r.With(h.limiter.Middleware(limitSave, principalKey)).Put("/events/{eventID}/page", h.save)
		r.Post("/events/{eventID}/page/publish", h.publish)
		r.Post("/events/{eventID}/page/unpublish", h.unpublish)
	})
}

func principalKey(r *http.Request) string {
	principal, _ := auth.From(r.Context())
	return principal.UserID
}

// organizerAndEvent reads the caller and the event id from the path.
func organizerAndEvent(w http.ResponseWriter, r *http.Request) (auth.Principal, string, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
		return p, "", false
	}
	id := strings.ToLower(chi.URLParam(r, "eventID"))
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, errEventGone)
		return p, "", false
	}
	return p, id, true
}

func (h *Handlers) editor(w http.ResponseWriter, r *http.Request) {
	p, id, ok := organizerAndEvent(w, r)
	if !ok {
		return
	}
	editor, err := h.service.Editor(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, editor)
}

func (h *Handlers) checkSlug(w http.ResponseWriter, r *http.Request) {
	p, id, ok := organizerAndEvent(w, r)
	if !ok {
		return
	}
	raw := r.URL.Query().Get("slug")
	if len(raw) > 100 {
		httpx.Error(w, r, apierr.BadRequest("SLUG_INVALID", "That address is too long."))
		return
	}
	check, err := h.service.CheckSlug(r.Context(), p, id, raw)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, check)
}

func (h *Handlers) save(w http.ResponseWriter, r *http.Request) {
	p, id, ok := organizerAndEvent(w, r)
	if !ok {
		return
	}
	var body SaveInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	page, err := h.service.Save(r.Context(), p, id, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"page": page})
}

func (h *Handlers) publish(w http.ResponseWriter, r *http.Request)   { h.setStatus(w, r, true) }
func (h *Handlers) unpublish(w http.ResponseWriter, r *http.Request) { h.setStatus(w, r, false) }

func (h *Handlers) setStatus(w http.ResponseWriter, r *http.Request, publish bool) {
	p, id, ok := organizerAndEvent(w, r)
	if !ok {
		return
	}
	page, err := h.service.SetStatus(r.Context(), p, id, publish)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"page": page})
}

func (h *Handlers) public(w http.ResponseWriter, r *http.Request) {
	viewer, _ := auth.From(r.Context())
	slug := chi.URLParam(r, "slug")
	dateID := strings.ToLower(r.URL.Query().Get("date"))
	if len(slug) > 100 || (dateID != "" && !uuidLike.MatchString(dateID)) {
		httpx.Error(w, r, errPageNone)
		return
	}
	page, err := h.service.PublicPage(r.Context(), viewer.UserID, slug, dateID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}
