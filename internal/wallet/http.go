package wallet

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
	// Looking up account names is limited: it would otherwise let someone
	// learn the name behind any account number.
	limitResolve  = ratelimit.Rule{Name: "account_resolve", Max: 30, Per: time.Hour}
	limitAccount  = ratelimit.Rule{Name: "payout_account", Max: 10, Per: time.Hour}
	limitWithdraw = ratelimit.Rule{Name: "withdraw", Max: 30, Per: time.Hour}

	uuidLike       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	idempotencyKey = regexp.MustCompile(`^[A-Za-z0-9_-]{8,100}$`)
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
		r.Get("/me/wallet", h.wallet)
		r.Get("/me/wallet/activity", h.activity)
		r.Get("/banks", h.banks)
		r.With(h.limiter.Middleware(limitResolve, principalKey)).Post("/me/payout-account/resolve", h.resolve)
		r.With(h.limiter.Middleware(limitAccount, principalKey)).Post("/me/payout-account/code", h.requestCode)
		r.With(h.limiter.Middleware(limitAccount, principalKey)).Put("/me/payout-account", h.setAccount)
		r.Delete("/me/payout-account", h.removeAccount)
		r.Get("/me/withdrawals/quote", h.quote)
		r.With(h.limiter.Middleware(limitWithdraw, principalKey)).Post("/me/withdrawals", h.withdraw)
		r.Get("/me/withdrawals", h.withdrawals)
		r.Get("/me/withdrawals/{withdrawalID}", h.withdrawal)
	})
}

func principalKey(r *http.Request) string {
	principal, _ := auth.From(r.Context())
	return principal.UserID
}

func caller(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
	}
	return p, ok
}

func (h *Handlers) wallet(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	wallet, err := h.service.Summary(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, wallet)
}

func (h *Handlers) activity(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit == 0 {
		limit = 30
	}
	page, err := h.service.Activity(r.Context(), p, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) banks(w http.ResponseWriter, r *http.Request) {
	banks, err := h.service.Banks(r.Context())
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": banks})
}

func (h *Handlers) resolve(w http.ResponseWriter, r *http.Request) {
	var body AccountInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	resolved, err := h.service.Resolve(r.Context(), body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, resolved)
}

func (h *Handlers) requestCode(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	receipt, err := h.service.RequestCode(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, receipt)
}

func (h *Handlers) setAccount(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	var body AccountInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	account, err := h.service.SetPayoutAccount(r.Context(), p, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"payoutAccount": account})
}

func (h *Handlers) quote(w http.ResponseWriter, r *http.Request) {
	amount, err := strconv.ParseInt(r.URL.Query().Get("amountKobo"), 10, 64)
	if err != nil {
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "Say how much, in kobo.").WithDetails(map[string]string{"field": "amountKobo"}))
		return
	}
	quote, err := h.service.Quote(amount)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, quote)
}

func (h *Handlers) withdraw(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	var body struct {
		AmountKobo int64 `json:"amountKobo"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	// Send the same key when retrying a "Withdraw" tap, to get the same withdrawal back.
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !idempotencyKey.MatchString(key) {
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "Use 8 to 100 letters, numbers, dashes or underscores.").
			WithDetails(map[string]string{"field": "Idempotency-Key"}))
		return
	}
	withdrawal, err := h.service.Withdraw(r.Context(), p, body.AmountKobo, key)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"withdrawal": withdrawal})
}

func (h *Handlers) withdrawals(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	items, err := h.service.Withdrawals(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handlers) withdrawal(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id := strings.ToLower(chi.URLParam(r, "withdrawalID"))
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, errWithdrawalGone)
		return
	}
	withdrawal, err := h.service.Withdrawal(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"withdrawal": withdrawal})
}

func (h *Handlers) removeAccount(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	if err := h.service.RemovePayoutAccount(r.Context(), p); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"removed": true})
}
