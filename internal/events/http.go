package events

import (
	"net/http"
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
	limitCreate     = ratelimit.Rule{Name: "event_create", Max: 30, Per: time.Hour}
	limitEdit       = ratelimit.Rule{Name: "event_edit", Max: 300, Per: time.Hour}
	limitPublicRead = ratelimit.Rule{Name: "public_read", Max: 6000, Per: time.Minute} // per address; see identity for why it is high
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
	// Public: the web shows these to people who aren't signed in.
	router.Group(func(r chi.Router) {
		r.Use(h.limiter.ByIP(limitPublicRead))
		r.Get("/categories", h.categories)
		r.With(auth.Optional(h.tokens, h.sessions)).Get("/events/{eventID}", h.page)
		r.Get("/events/{eventID}/reviews", h.reviews)
	})

	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))

		r.With(h.limiter.Middleware(limitCreate, principalKey)).Post("/events", h.create)
		r.Group(func(r chi.Router) {
			r.Use(h.limiter.Middleware(limitEdit, principalKey))
			r.Patch("/events/{eventID}", h.update)
			r.Delete("/events/{eventID}", h.delete)
			r.Post("/events/{eventID}/publish", h.publish)
			r.Post("/events/{eventID}/unpublish", h.unpublish)
			r.Post("/events/{eventID}/staff", h.addStaff)
			r.Delete("/events/{eventID}/staff/{userID}", h.removeStaff)
		})
		r.Get("/events/{eventID}/staff", h.staff)
		r.Put("/events/{eventID}/rating", h.rate)
		r.Delete("/events/{eventID}/rating", h.deleteRating)
		r.Put("/events/{eventID}/reminder", h.setReminder)
		r.Post("/events/{eventID}/save", h.save)
		r.Delete("/events/{eventID}/save", h.unsave)

		r.With(h.limiter.Middleware(limitEdit, principalKey)).Get("/venues/search", h.suggestVenues)
		r.Get("/me/saved-events", h.saved)
		r.Get("/me/hosting", h.hosting)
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

// pathID reads an id from the path; anything that isn't one can't exist.
func pathID(w http.ResponseWriter, r *http.Request, name string, notFound error) (string, bool) {
	id := strings.ToLower(chi.URLParam(r, name))
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, notFound)
		return "", false
	}
	return id, true
}

func eventID(w http.ResponseWriter, r *http.Request) (string, bool) {
	return pathID(w, r, "eventID", errNotFound)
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

func (h *Handlers) suggestVenues(w http.ResponseWriter, r *http.Request) {
	var lat, lng *float64
	if raw := r.URL.Query().Get("lat"); raw != "" {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || value < -90 || value > 90 {
			httpx.Error(w, r, invalid("lat", "lat is between -90 and 90."))
			return
		}
		lat = &value
	}
	if raw := r.URL.Query().Get("lng"); raw != "" {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || value < -180 || value > 180 {
			httpx.Error(w, r, invalid("lng", "lng is between -180 and 180."))
			return
		}
		lng = &value
	}
	if (lat == nil) != (lng == nil) {
		httpx.Error(w, r, invalid("lat", "Send lat and lng together."))
		return
	}
	items, err := h.service.SuggestVenues(r.Context(), r.URL.Query().Get("q"), lat, lng)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handlers) categories(w http.ResponseWriter, r *http.Request) {
	categories, err := h.service.Categories(r.Context())
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": categories})
}

func (h *Handlers) page(w http.ResponseWriter, r *http.Request) {
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	viewer, _ := auth.From(r.Context())
	dateID := strings.ToLower(r.URL.Query().Get("date"))
	if dateID != "" && !uuidLike.MatchString(dateID) {
		httpx.Error(w, r, errDateNotFound)
		return
	}
	page, err := h.service.Page(r.Context(), viewer.UserID, id, dateID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) create(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body EventInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	id, err := h.service.Create(r.Context(), p, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	// The organizer's view of what was saved, so the app needs no second call.
	page, err := h.service.Page(r.Context(), p.UserID, id, "")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, page)
}

func (h *Handlers) update(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	var body EventInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := h.service.Update(r.Context(), p, id, body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	h.respondWithPage(w, r, p, id)
}

func (h *Handlers) respondWithPage(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
	page, err := h.service.Page(r.Context(), p.UserID, id, "")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) unpublish(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	if err := h.service.Unpublish(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	h.respondWithPage(w, r, p, id)
}

func (h *Handlers) publish(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	if err := h.service.Publish(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	h.respondWithPage(w, r, p, id)
}

func (h *Handlers) delete(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	if err := h.service.Delete(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (h *Handlers) staff(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	staff, err := h.service.Staff(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": staff})
}

func (h *Handlers) addStaff(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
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
		httpx.Error(w, r, apierr.New(404, "USER_NOT_FOUND", "We couldn't find that person."))
		return
	}
	if err := h.service.AddStaff(r.Context(), p, id, userID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	h.staff(w, r)
}

func (h *Handlers) removeStaff(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	userID, ok := pathID(w, r, "userID", apierr.New(404, "USER_NOT_FOUND", "We couldn't find that person."))
	if !ok {
		return
	}
	if err := h.service.RemoveStaff(r.Context(), p, id, userID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	h.staff(w, r)
}

func (h *Handlers) save(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	state, err := h.service.Save(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, state)
}

func (h *Handlers) unsave(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	state, err := h.service.Unsave(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, state)
}

func (h *Handlers) saved(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	limit, err := limitParam(r, 20, 50)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var upcoming bool
	switch r.URL.Query().Get("when") {
	case "", "upcoming":
		upcoming = true
	case "past":
	default:
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "when is upcoming or past."))
		return
	}
	page, err := h.service.Saved(r.Context(), p, upcoming, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) hosting(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	limit, err := limitParam(r, 20, 50)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var upcoming bool
	switch r.URL.Query().Get("when") {
	case "", "upcoming":
		upcoming = true
	case "past":
	default:
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "when is upcoming or past."))
		return
	}
	page, err := h.service.Hosting(r.Context(), p, upcoming, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) rate(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	var body struct {
		Rating int    `json:"rating"`
		Review string `json:"review"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	review, err := h.service.Rate(r.Context(), p, id, body.Rating, body.Review)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"rating": review})
}

func (h *Handlers) deleteRating(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	if err := h.service.DeleteRating(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (h *Handlers) reviews(w http.ResponseWriter, r *http.Request) {
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	limit, err := limitParam(r, 20, 50)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page, err := h.service.Reviews(r.Context(), id, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) setReminder(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	id, ok := eventID(w, r)
	if !ok {
		return
	}
	var body Reminder
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	reminder, err := h.service.SetReminder(r.Context(), p, id, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"reminder": reminder})
}
