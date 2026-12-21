package discovery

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
	limitPublicRead = ratelimit.Rule{Name: "public_read", Max: 6000, Per: time.Minute} // per address; see identity for why it is high
	limitSearch     = ratelimit.Rule{Name: "search", Max: 1200, Per: time.Minute}

	categorySlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
)

const (
	defaultRadiusKm = 15.0
	maxRadiusKm     = 100.0
	maxPriceKobo    = 1_000_000_000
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
	router.With(auth.Require(h.tokens, h.sessions)).Get("/home", h.home)

	// Public: the web's "find events" pages work signed out.
	router.Group(func(r chi.Router) {
		r.Use(h.limiter.ByIP(limitPublicRead), auth.Optional(h.tokens, h.sessions))
		r.Get("/discover", h.discover)
		r.Get("/discover/map", h.mapPins)
		r.Get("/discover/calendar", h.calendar)
		r.Get("/discover/cities", h.cities)
		r.Get("/featured", h.featured)
		r.With(h.limiter.ByIP(limitSearch)).Get("/search", h.search)
	})
}

func number(query url.Values, field string, min, max float64) (*float64, error) {
	raw := query.Get(field)
	if raw == "" {
		return nil, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || value < min || value > max {
		return nil, invalid(field, field+" must be a number from "+strconv.FormatFloat(min, 'f', -1, 64)+" to "+strconv.FormatFloat(max, 'f', -1, 64)+".")
	}
	return &value, nil
}

func flag(query url.Values, field string) (bool, error) {
	switch query.Get(field) {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	}
	return false, invalid(field, field+" is true or false.")
}

func limitParam(query url.Values, fallback, max int32) (int32, error) {
	raw := query.Get("limit")
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || value < 1 || value > int64(max) {
		return 0, invalid("limit", "limit must be between 1 and "+strconv.Itoa(int(max))+".")
	}
	return int32(value), nil
}

// filters reads the filters every discovery view shares.
func filters(query url.Values) (Filters, string, error) {
	var f Filters
	var err error
	var zoneName string
	if f.Zone, zoneName, err = zoneOf(query.Get("tz")); err != nil {
		return f, "", err
	}
	f.When, f.On = query.Get("when"), query.Get("on")
	if f.Category = query.Get("category"); f.Category != "" && !categorySlug.MatchString(f.Category) {
		return f, "", invalid("category", "That category doesn't exist.")
	}
	f.City = strings.TrimSpace(query.Get("city"))
	if len([]rune(f.City)) > 80 || strings.ContainsRune(f.City, 0) {
		return f, "", invalid("city", "That city name is too long.")
	}
	if f.Free, err = flag(query, "free"); err != nil {
		return f, "", err
	}
	if raw := query.Get("priceMax"); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value < 0 || value > maxPriceKobo {
			return f, "", invalid("priceMax", "priceMax is an amount in kobo.")
		}
		f.PriceMax = &value
	}
	if f.NearLat, err = number(query, "lat", -90, 90); err != nil {
		return f, "", err
	}
	if f.NearLng, err = number(query, "lng", -180, 180); err != nil {
		return f, "", err
	}
	if (f.NearLat == nil) != (f.NearLng == nil) {
		return f, "", invalid("lat", "Send lat and lng together.")
	}
	radius, err := number(query, "radiusKm", 0.5, maxRadiusKm)
	if err != nil {
		return f, "", err
	}
	f.RadiusM = defaultRadiusKm * 1000
	if radius != nil {
		f.RadiusM = *radius * 1000
	}
	return f, zoneName, nil
}

func (h *Handlers) home(w http.ResponseWriter, r *http.Request) {
	viewer, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
		return
	}
	zone, _, err := zoneOf(r.URL.Query().Get("tz"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	home, err := h.service.Home(r.Context(), viewer, zone)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, home)
}

func (h *Handlers) discover(w http.ResponseWriter, r *http.Request) {
	viewer, _ := auth.From(r.Context())
	query := r.URL.Query()
	f, _, err := filters(query)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	limit, err := limitParam(query, 20, 50)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var cheapest bool
	switch query.Get("sort") {
	case "", "soonest":
	case "cheapest":
		cheapest = true
	default:
		httpx.Error(w, r, invalid("sort", "sort is soonest or cheapest."))
		return
	}
	page, err := h.service.Discover(r.Context(), viewer, DiscoverQuery{Filters: f, Cheapest: cheapest, Cursor: query.Get("cursor"), Limit: limit})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) mapPins(w http.ResponseWriter, r *http.Request) {
	viewer, _ := auth.From(r.Context())
	query := r.URL.Query()
	f, _, err := filters(query)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if f.NearLat == nil {
		httpx.Error(w, r, invalid("lat", "Send the map's centre as lat and lng."))
		return
	}
	limit, err := limitParam(query, 40, 80)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	pins, err := h.service.Map(r.Context(), viewer, f, limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"pins": pins})
}

func (h *Handlers) cities(w http.ResponseWriter, r *http.Request) {
	cities, err := h.service.Cities(r.Context())
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": cities})
}

func (h *Handlers) featured(w http.ResponseWriter, r *http.Request) {
	viewer, _ := auth.From(r.Context())
	items, err := h.service.Featured(r.Context(), viewer, r.URL.Query().Get("city"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handlers) calendar(w http.ResponseWriter, r *http.Request) {
	viewer, _ := auth.From(r.Context())
	query := r.URL.Query()
	f, zoneName, err := filters(query)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	calendar, err := h.service.Calendar(r.Context(), viewer, query.Get("month"), f, zoneName)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, calendar)
}

func (h *Handlers) search(w http.ResponseWriter, r *http.Request) {
	viewer, _ := auth.From(r.Context())
	query := r.URL.Query()
	term := query.Get("q")
	if len([]rune(term)) > 60 || strings.ContainsRune(term, 0) {
		httpx.Error(w, r, invalid("q", "That search is too long."))
		return
	}
	limit, err := limitParam(query, 8, 20)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	result, err := h.service.Search(r.Context(), viewer, term, limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}
