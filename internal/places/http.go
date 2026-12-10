package places

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
)

// Per person: typing an address sends a few lookups; this stops scraping.
var limitLookup = ratelimit.Rule{Name: "place_lookup", Max: 120, Per: time.Hour}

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
		r.Use(h.limiter.Middleware(limitLookup, func(r *http.Request) string {
			principal, _ := auth.From(r.Context())
			return principal.UserID
		}))
		r.Get("/places/search", h.search)
		r.Get("/places/reverse", h.reverse)
	})
}

func (h *Handlers) search(w http.ResponseWriter, r *http.Request) {
	items, err := h.service.Search(r.Context(), r.URL.Query().Get("q"), r.URL.Query().Get("country"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handlers) reverse(w http.ResponseWriter, r *http.Request) {
	latitude, errLat := strconv.ParseFloat(r.URL.Query().Get("lat"), 64)
	longitude, errLng := strconv.ParseFloat(r.URL.Query().Get("lng"), 64)
	if errLat != nil || errLng != nil {
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "Send lat and lng."))
		return
	}
	place, err := h.service.Reverse(r.Context(), latitude, longitude)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"place": place})
}
