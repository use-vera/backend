package door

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
	// A busy door scans a lot; this only stops a runaway client.
	limitScan   = ratelimit.Rule{Name: "check_in", Max: 3000, Per: time.Minute}
	limitRoster = ratelimit.Rule{Name: "roster", Max: 120, Per: time.Minute}
	// The app reports at most once a minute per open ticket; this allows a few tickets.
	limitLocation = ratelimit.Rule{Name: "ticket_location", Max: 30, Per: time.Minute}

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
	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))
		r.With(h.limiter.Middleware(limitScan, principalKey)).Post("/events/{eventID}/dates/{dateID}/check-in", h.checkIn)
		r.With(h.limiter.Middleware(limitRoster, principalKey)).Get("/events/{eventID}/dates/{dateID}/roster", h.roster)
		r.With(h.limiter.Middleware(limitRoster, principalKey)).Post("/events/{eventID}/dates/{dateID}/check-ins", h.upload)
		r.Get("/events/{eventID}/dates/{dateID}/check-in/conflicts", h.conflicts)
		r.With(h.limiter.Middleware(limitLocation, principalKey)).Put("/tickets/{ticketID}/location", h.reportLocation)
		r.Post("/events/{eventID}/check-in/devices", h.registerDevice)
		r.Get("/events/{eventID}/check-in/devices", h.devices)
		r.Delete("/events/{eventID}/check-in/devices/{deviceID}", h.revokeDevice)
	})
}

func principalKey(r *http.Request) string {
	principal, _ := auth.From(r.Context())
	return principal.UserID
}

// ids reads the caller and the ids in the path.
func ids(w http.ResponseWriter, r *http.Request, names ...string) (auth.Principal, []string, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
		return p, nil, false
	}
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = strings.ToLower(chi.URLParam(r, name))
		if !uuidLike.MatchString(out[i]) {
			httpx.Error(w, r, errNotFound)
			return p, nil, false
		}
	}
	return p, out, true
}

func (h *Handlers) checkIn(w http.ResponseWriter, r *http.Request) {
	p, path, ok := ids(w, r, "eventID", "dateID")
	if !ok {
		return
	}
	var body ScanInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	result, err := h.service.CheckIn(r.Context(), p, path[1], body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}

func (h *Handlers) reportLocation(w http.ResponseWriter, r *http.Request) {
	p, path, ok := ids(w, r, "ticketID")
	if !ok {
		return
	}
	var body LocationInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := h.service.ReportLocation(r.Context(), p, path[0], body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"saved": true})
}

func (h *Handlers) roster(w http.ResponseWriter, r *http.Request) {
	p, path, ok := ids(w, r, "eventID", "dateID")
	if !ok {
		return
	}
	var since *time.Time
	if raw := r.URL.Query().Get("since"); raw != "" {
		// An unencoded "+" in the offset arrives as a space.
		at, err := time.Parse(time.RFC3339Nano, strings.ReplaceAll(raw, " ", "+"))
		if err != nil {
			httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "since is the time the last sync gave."))
			return
		}
		since = &at
	}
	roster, err := h.service.DateRoster(r.Context(), p, path[0], path[1], since)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, roster)
}

func (h *Handlers) upload(w http.ResponseWriter, r *http.Request) {
	p, path, ok := ids(w, r, "eventID", "dateID")
	if !ok {
		return
	}
	var body struct {
		DeviceID string         `json:"deviceId"`
		Scans    []UploadedScan `json:"scans"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	device := strings.ToLower(body.DeviceID)
	if !uuidLike.MatchString(device) {
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "Send the phone's deviceId from registering it."))
		return
	}
	results, err := h.service.Upload(r.Context(), p, path[0], path[1], device, body.Scans)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"results": results})
}

func (h *Handlers) conflicts(w http.ResponseWriter, r *http.Request) {
	p, path, ok := ids(w, r, "eventID", "dateID")
	if !ok {
		return
	}
	conflicts, err := h.service.Conflicts(r.Context(), p, path[0], path[1])
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": conflicts})
}

func (h *Handlers) registerDevice(w http.ResponseWriter, r *http.Request) {
	p, path, ok := ids(w, r, "eventID")
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	device, err := h.service.RegisterDevice(r.Context(), p, path[0], body.Name)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"device": device})
}

func (h *Handlers) devices(w http.ResponseWriter, r *http.Request) {
	p, path, ok := ids(w, r, "eventID")
	if !ok {
		return
	}
	devices, err := h.service.Devices(r.Context(), p, path[0])
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": devices})
}

func (h *Handlers) revokeDevice(w http.ResponseWriter, r *http.Request) {
	p, path, ok := ids(w, r, "eventID", "deviceID")
	if !ok {
		return
	}
	if err := h.service.RevokeDevice(r.Context(), p, path[0], path[1]); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"revoked": true})
}
