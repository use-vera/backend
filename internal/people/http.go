package people

import (
	"net/http"
	"net/url"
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
	// Following and blocking in bulk is what spam and harassment look like.
	limitFollow = ratelimit.Rule{Name: "follow", Max: 200, Per: time.Hour}
	limitBlock  = ratelimit.Rule{Name: "block", Max: 100, Per: time.Hour}
	limitSearch = ratelimit.Rule{Name: "people_search", Max: 120, Per: time.Minute}

	uuidLike = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	// The handle alphabet; anything else can't be a handle, so it isn't looked up.
	handleLike = regexp.MustCompile(`^[a-z0-9._]{3,24}$`)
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

		r.Get("/me/blocks", h.listBlocked)

		r.With(h.limiter.Middleware(limitSearch, principalKey)).Get("/people/search", h.search)
		r.Get("/people/suggested", h.suggested)
		r.Get("/people/{ref}", h.profile)
		r.Get("/people/{userID}/followers", h.followers)
		r.Get("/people/{userID}/following", h.following)
		r.With(h.limiter.Middleware(limitFollow, principalKey)).Post("/people/{userID}/follow", h.follow)
		r.Delete("/people/{userID}/follow", h.unfollow)
		r.With(h.limiter.Middleware(limitBlock, principalKey)).Post("/people/{userID}/block", h.block)
		r.Delete("/people/{userID}/block", h.unblock)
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

// userID reads a person id from the path. Anything that isn't one is
// answered as "not found" without touching the database.
func userID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := chi.URLParam(r, "userID")
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, errNotFound)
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

func searchParam(r *http.Request, field string) (string, error) {
	value := strings.TrimSpace(r.URL.Query().Get(field))
	if len([]rune(value)) > 60 || strings.ContainsRune(value, 0) {
		return "", apierr.BadRequest("VALIDATION_FAILED", "That search is too long.")
	}
	return value, nil
}

func (h *Handlers) profile(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	raw := chi.URLParam(r, "ref")
	// The router hands over the path as sent, so "@" may still be "%40".
	if decoded, err := url.PathUnescape(raw); err == nil {
		raw = decoded
	}
	var ref Ref
	switch handle := strings.ToLower(strings.TrimPrefix(raw, "@")); {
	case uuidLike.MatchString(raw):
		ref.ID = strings.ToLower(raw)
	case handleLike.MatchString(handle):
		ref.Handle = handle
	default:
		httpx.Error(w, r, errNotFound)
		return
	}
	profile, err := h.service.Profile(r.Context(), p, ref)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, profile)
}

func (h *Handlers) followers(w http.ResponseWriter, r *http.Request) { h.connections(w, r, true) }
func (h *Handlers) following(w http.ResponseWriter, r *http.Request) { h.connections(w, r, false) }

func (h *Handlers) connections(w http.ResponseWriter, r *http.Request, followers bool) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := userID(w, r)
	if !ok {
		return
	}
	limit, err := limitParam(r, 20, 50)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	search, err := searchParam(r, "q")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	query := ConnectionQuery{UserID: id, Search: search, Cursor: r.URL.Query().Get("cursor"), Limit: limit}
	var page ConnectionPage
	if followers {
		page, err = h.service.Followers(r.Context(), p, query)
	} else {
		page, err = h.service.Following(r.Context(), p, query)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) follow(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := userID(w, r)
	if !ok {
		return
	}
	state, err := h.service.Follow(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, state)
}

func (h *Handlers) unfollow(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := userID(w, r)
	if !ok {
		return
	}
	state, err := h.service.Unfollow(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, state)
}

func (h *Handlers) block(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := userID(w, r)
	if !ok {
		return
	}
	if err := h.service.Block(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"userId": id, "blocked": true})
}

func (h *Handlers) unblock(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := userID(w, r)
	if !ok {
		return
	}
	if err := h.service.Unblock(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"userId": id, "blocked": false})
}

func (h *Handlers) listBlocked(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	people, err := h.service.Blocked(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": people})
}

func (h *Handlers) search(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	limit, err := limitParam(r, 10, 20)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	term, err := searchParam(r, "q")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	people, err := h.service.Search(r.Context(), p, term, limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": people})
}

func (h *Handlers) suggested(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	limit, err := limitParam(r, 12, 20)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	hosts, err := h.service.Suggested(r.Context(), p, limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": hosts})
}
