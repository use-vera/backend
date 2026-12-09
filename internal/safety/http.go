package safety

import (
	"net/http"
	"regexp"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
)

var (
	// Re-sending a report only refreshes it; this stops a script flooding.
	limitReport    = ratelimit.Rule{Name: "emergency_report", Max: 10, Per: time.Minute}
	limitBroadcast = ratelimit.Rule{Name: "emergency_broadcast", Max: 30, Per: time.Hour}

	uuidLike = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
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
		r.With(h.limiter.Middleware(limitReport, principalKey)).Post("/events/{eventID}/emergency-reports", h.report)
		r.Get("/events/{eventID}/emergency", h.active)
		r.Get("/events/{eventID}/safety", h.overview)
		r.Patch("/events/{eventID}/safety", h.updateSettings)
		r.Get("/events/{eventID}/emergencies/{emergencyID}", h.detail)
		r.With(h.limiter.Middleware(limitBroadcast, principalKey)).Post("/events/{eventID}/emergencies/{emergencyID}/broadcasts", h.broadcast)
		r.Post("/events/{eventID}/emergencies/{emergencyID}/resolve", h.resolve)
	})
}

func principalKey(r *http.Request) string {
	p, _ := auth.From(r.Context())
	return p.UserID
}

// ids reads the signed-in person and the path's ids; anything malformed is
// simply not found.
func ids(w http.ResponseWriter, r *http.Request, names ...string) (auth.Principal, []string, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
		return p, nil, false
	}
	values := make([]string, len(names))
	for i, name := range names {
		values[i] = chi.URLParam(r, name)
		if !uuidLike.MatchString(values[i]) {
			if name == "eventID" {
				httpx.Error(w, r, errNotManager)
			} else {
				httpx.Error(w, r, errEmergencyNotFound)
			}
			return p, nil, false
		}
	}
	return p, values, true
}

func (h *Handlers) report(w http.ResponseWriter, r *http.Request) {
	p, v, ok := ids(w, r, "eventID")
	if !ok {
		return
	}
	var body Report
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	emergencyID, err := h.service.File(r.Context(), p, v[0], body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"received": true, "emergencyId": emergencyID})
}

func (h *Handlers) active(w http.ResponseWriter, r *http.Request) {
	p, v, ok := ids(w, r, "eventID")
	if !ok {
		return
	}
	alert, err := h.service.ActiveAlert(r.Context(), p, v[0])
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"alert": alert})
}

func (h *Handlers) overview(w http.ResponseWriter, r *http.Request) {
	p, v, ok := ids(w, r, "eventID")
	if !ok {
		return
	}
	overview, err := h.service.Overview(r.Context(), p, v[0])
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, overview)
}

func (h *Handlers) updateSettings(w http.ResponseWriter, r *http.Request) {
	p, v, ok := ids(w, r, "eventID")
	if !ok {
		return
	}
	var body SettingsPatch
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	settings, err := h.service.UpdateSettings(r.Context(), p, v[0], body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, settings)
}

func (h *Handlers) detail(w http.ResponseWriter, r *http.Request) {
	p, v, ok := ids(w, r, "eventID", "emergencyID")
	if !ok {
		return
	}
	detail, err := h.service.Detail(r.Context(), p, v[0], v[1])
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, detail)
}

func (h *Handlers) broadcast(w http.ResponseWriter, r *http.Request) {
	p, v, ok := ids(w, r, "eventID", "emergencyID")
	if !ok {
		return
	}
	var body struct {
		Message string `json:"message"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	id, err := h.service.Broadcast(r.Context(), p, v[0], v[1], body.Message)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]string{"id": id})
}

func (h *Handlers) resolve(w http.ResponseWriter, r *http.Request) {
	p, v, ok := ids(w, r, "eventID", "emergencyID")
	if !ok {
		return
	}
	var body struct {
		FalseAlarm bool   `json:"falseAlarm"`
		Note       string `json:"note"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := h.service.Resolve(r.Context(), p, v[0], v[1], body.FalseAlarm, body.Note); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "resolved"})
}
