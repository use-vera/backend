package payments

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
)

var limitRemove = ratelimit.Rule{Name: "card_remove", Max: 30, Per: time.Hour}

type Handlers struct {
	gateway  *Gateway
	tokens   *auth.Tokens
	sessions auth.SessionChecker
	limiter  *ratelimit.Limiter
}

func NewHandlers(gateway *Gateway, tokens *auth.Tokens, sessions auth.SessionChecker, limiter *ratelimit.Limiter) *Handlers {
	return &Handlers{gateway: gateway, tokens: tokens, sessions: sessions, limiter: limiter}
}

func (h *Handlers) Routes(router chi.Router) {
	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))
		r.Get("/me/payment-options", h.options)
		r.With(h.limiter.Middleware(limitRemove, func(r *http.Request) string {
			p, _ := auth.From(r.Context())
			return p.UserID
		})).Delete("/me/cards/{cardID}", h.remove)
	})
}

func (h *Handlers) options(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
		return
	}
	options, err := h.gateway.Options(r.Context(), p.UserID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, options)
}

func (h *Handlers) remove(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
		return
	}
	id := strings.ToLower(chi.URLParam(r, "cardID"))
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, errCardNotFound)
		return
	}
	if err := h.gateway.Remove(r.Context(), p.UserID, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"removed": true})
}
