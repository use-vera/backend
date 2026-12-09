package assistant

import (
	"bytes"
	"encoding/json"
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

// The daily limit is the real cap; this only stops rapid-fire questions
// hammering the model.
var limitAsk = ratelimit.Rule{Name: "assistant_ask", Max: 8, Per: time.Minute}

// askDeadline is how long a reply may take to write. Longer than the
// server's usual limit: she may call the model a few times.
const askDeadline = 90 * time.Second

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
		r.Get("/me/assistant", h.settings)
		r.Patch("/me/assistant", h.updateSettings)
		r.Get("/me/assistant/messages", h.messages)
		r.With(h.limiter.Middleware(limitAsk, principalKey)).Post("/me/assistant/messages", h.ask)
		r.Delete("/me/assistant/messages", h.clear)
	})
}

func principalKey(r *http.Request) string {
	p, _ := auth.From(r.Context())
	return p.UserID
}

func principal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
	}
	return p, ok
}

func (h *Handlers) settings(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	settings, err := h.service.Settings(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, settings)
}

func (h *Handlers) updateSettings(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
		Sees    *struct {
			Location  *bool `json:"location"`
			Weather   *bool `json:"weather"`
			Following *bool `json:"following"`
			Calendar  *bool `json:"calendar"`
			Budget    *bool `json:"budget"`
		} `json:"sees"`
		// Raw, so a null (clear it) can be told from leaving it out.
		WeeklyBudgetKobo json.RawMessage `json:"weeklyBudgetKobo"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	patch := SettingsPatch{Enabled: body.Enabled}
	if body.Sees != nil {
		patch.Location, patch.Weather, patch.Following, patch.Calendar, patch.Budget =
			body.Sees.Location, body.Sees.Weather, body.Sees.Following, body.Sees.Calendar, body.Sees.Budget
	}
	if len(body.WeeklyBudgetKobo) > 0 {
		patch.SetBudget = true
		if !bytes.Equal(body.WeeklyBudgetKobo, []byte("null")) {
			var budget int64
			if err := json.Unmarshal(body.WeeklyBudgetKobo, &budget); err != nil {
				httpx.Error(w, r, invalid("weeklyBudgetKobo", "Set a budget in kobo, or null to clear it."))
				return
			}
			patch.WeeklyBudgetKobo = &budget
		}
	}
	settings, err := h.service.UpdateSettings(r.Context(), p, patch)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, settings)
}

func (h *Handlers) messages(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	limit := int32(30)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || value < 1 || value > 100 {
			httpx.Error(w, r, invalid("limit", "limit must be between 1 and 100."))
			return
		}
		limit = int32(value)
	}
	page, err := h.service.Messages(r.Context(), p, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) ask(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		Text     string `json:"text"`
		Location *Point `json:"location"`
		Busy     []Span `json:"busy"`
		TZ       string `json:"tz"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	q := Question{Text: body.Text, Location: body.Location, Busy: body.Busy}
	if name := strings.TrimSpace(body.TZ); name != "" {
		zone, err := time.LoadLocation(name)
		if err != nil || name == "Local" {
			httpx.Error(w, r, invalid("tz", "That time zone isn't one we know."))
			return
		}
		q.Zone = zone
	}
	// A reply can take longer than the server's usual write limit.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(askDeadline)) // best effort: a writer that can't is still bounded by the default
	answer, err := h.service.Ask(r.Context(), p, q)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, answer)
}

func (h *Handlers) clear(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	if err := h.service.Clear(r.Context(), p); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"cleared": true})
}
