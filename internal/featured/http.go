package featured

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
	limitBook = ratelimit.Rule{Name: "featured_book", Max: 30, Per: time.Hour}
	limitRead = ratelimit.Rule{Name: "ads_read", Max: 6000, Per: time.Minute}
	// High because the web reports for all its visitors from one address.
	limitSeen = ratelimit.Rule{Name: "ads_seen", Max: 6000, Per: time.Minute}
	uuidLike  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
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
	// Anyone can see what's promoted, signed in or not.
	router.Group(func(r chi.Router) {
		r.Use(auth.Optional(h.tokens, h.sessions))
		r.With(h.limiter.ByIP(limitRead)).Get("/ads/banners", h.banners)
		r.With(h.limiter.ByIP(limitSeen)).Post("/ads/seen", h.seen)
		r.With(h.limiter.ByIP(limitSeen)).Post("/ads/visits", h.visited)
	})
	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))
		r.Get("/ads/options", h.options)
		r.With(h.limiter.Middleware(limitBook, principalKey)).Post("/events/{eventID}/ads", h.promote)
		r.Get("/me/ads", h.ads)
		r.Get("/me/ads/{bookingID}", h.insights)
		r.With(h.limiter.Middleware(limitBook, principalKey)).Put("/ads/{bookingID}/banner", h.replaceBanner)
		r.Post("/ads/{bookingID}/refund", h.giveBack)
		r.Get("/featured/availability", h.availability)
		r.With(h.limiter.Middleware(limitBook, principalKey)).Post("/events/{eventID}/featured", h.book)
		r.Get("/events/{eventID}/featured", h.bookings)
		r.Post("/featured/{bookingID}/verify", h.verify)
	})
}

func principalKey(r *http.Request) string {
	principal, _ := auth.From(r.Context())
	return principal.UserID
}

func caller(w http.ResponseWriter, r *http.Request, name string, notFound error) (auth.Principal, string, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
		return p, "", false
	}
	id := strings.ToLower(chi.URLParam(r, name))
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, notFound)
		return p, "", false
	}
	return p, id, true
}

func (h *Handlers) availability(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days == 0 {
		days = 30
	}
	p, _ := auth.From(r.Context())
	out, err := h.service.Availability(r.Context(), p, r.URL.Query().Get("from"), days)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handlers) banners(w http.ResponseWriter, r *http.Request) {
	viewer, _ := auth.From(r.Context())
	out, err := h.service.Banners(r.Context(), viewer)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handlers) seen(w http.ResponseWriter, r *http.Request) {
	viewer, _ := auth.From(r.Context())
	var body struct {
		Seen []Seen `json:"seen"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := h.service.Count(r.Context(), viewer, body.Seen); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"counted": true})
}

func (h *Handlers) visited(w http.ResponseWriter, r *http.Request) {
	viewer, _ := auth.From(r.Context())
	var body Visit
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := h.service.Visited(r.Context(), viewer, body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"counted": true})
}

func (h *Handlers) insights(w http.ResponseWriter, r *http.Request) {
	p, id, ok := caller(w, r, "bookingID", errBookingNotFound)
	if !ok {
		return
	}
	ad, insights, err := h.service.MyInsights(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"ad": ad, "insights": insights})
}

func (h *Handlers) options(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days == 0 {
		days = MaxDays
	}
	p, _ := auth.From(r.Context())
	out, err := h.service.Options(r.Context(), p, r.URL.Query().Get("from"), days, strings.ToLower(r.URL.Query().Get("eventId")))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handlers) promote(w http.ResponseWriter, r *http.Request) {
	p, id, ok := caller(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	var body PromoteInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	booking, err := h.service.Promote(r.Context(), p, id, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"booking": booking})
}

func (h *Handlers) ads(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.From(r.Context())
	items, err := h.service.Ads(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handlers) book(w http.ResponseWriter, r *http.Request) {
	p, id, ok := caller(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	var body BookInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	booking, err := h.service.Book(r.Context(), p, id, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"booking": booking})
}

func (h *Handlers) bookings(w http.ResponseWriter, r *http.Request) {
	p, id, ok := caller(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	items, err := h.service.Bookings(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handlers) verify(w http.ResponseWriter, r *http.Request) {
	p, id, ok := caller(w, r, "bookingID", errBookingNotFound)
	if !ok {
		return
	}
	booking, err := h.service.Verify(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"booking": booking})
}
