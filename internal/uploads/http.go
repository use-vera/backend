package uploads

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
)

var limitUploads = ratelimit.Rule{Name: "upload_start", Max: 60, Per: time.Hour}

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
	router.With(auth.Require(h.tokens, h.sessions), h.limiter.Middleware(limitUploads, func(r *http.Request) string {
		p, _ := auth.From(r.Context())
		return p.UserID
	})).Post("/uploads", h.start)
}

func (h *Handlers) start(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
		return
	}
	var body struct {
		Purpose string `json:"purpose"`
		Kind    string `json:"kind"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	permission, err := h.service.Start(r.Context(), p, Purpose(body.Purpose), body.Kind)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, permission)
}
