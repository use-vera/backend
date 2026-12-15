package together

import (
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/ratelimit"
)

var (
	limitInvite = ratelimit.Rule{Name: "together_invite", Max: 60, Per: time.Hour}
	limitPay    = ratelimit.Rule{Name: "together_pay", Max: 30, Per: time.Hour}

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
		r.Post("/together", h.create)
		r.Get("/together", h.mine)
		r.Get("/together/{groupID}", h.group)
		r.With(h.limiter.Middleware(limitInvite, principalKey)).Post("/together/{groupID}/invites", h.invite)
		r.Post("/together/{groupID}/respond", h.respond)
		r.Post("/together/{groupID}/leave", h.leave)
		r.Post("/together/{groupID}/members/{userID}/remind", h.remind)
		r.Post("/together/{groupID}/tickets", h.sendTicket)
		r.Post("/together/shares/{shareID}/on-me", h.onMe)
		r.Post("/together/shares/{shareID}/nudge", h.nudge)
		r.With(h.limiter.Middleware(limitPay, principalKey)).Post("/together/shares/{shareID}/pay", h.pay)
		r.Post("/together/shares/{shareID}/verify", h.verify)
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

func pathID(w http.ResponseWriter, r *http.Request, name string, notFound error) (string, bool) {
	id := chi.URLParam(r, name)
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, notFound)
		return "", false
	}
	return strings.ToLower(id), true
}

func bodyID(value, field string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if !uuidLike.MatchString(value) {
		return "", invalid(field, field+" isn't a valid id.")
	}
	return value, nil
}

func (h *Handlers) create(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		DateID string `json:"dateId"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	dateID, err := bodyID(body.DateID, "dateId")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	group, err := h.service.Create(r.Context(), p, dateID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"group": group})
}

func (h *Handlers) mine(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	dateID := ""
	if raw := r.URL.Query().Get("dateId"); raw != "" {
		var err error
		if dateID, err = bodyID(raw, "dateId"); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	groups, err := h.service.Mine(r.Context(), p, dateID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": groups})
}

func (h *Handlers) group(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	groupID, ok := pathID(w, r, "groupID", errGroupNotFound)
	if !ok {
		return
	}
	group, err := h.service.Group(r.Context(), p, groupID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"group": group})
}

func (h *Handlers) invite(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	groupID, ok := pathID(w, r, "groupID", errGroupNotFound)
	if !ok {
		return
	}
	var body struct {
		UserIDs []string `json:"userIds"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	ids := make([]string, 0, len(body.UserIDs))
	for _, raw := range body.UserIDs {
		id, err := bodyID(raw, "userIds")
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		ids = append(ids, id)
	}
	invited, err := h.service.Invite(r.Context(), p, groupID, ids)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	group, err := h.service.Group(r.Context(), p, groupID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"invited": invited, "group": group})
}

func (h *Handlers) respond(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	groupID, ok := pathID(w, r, "groupID", errGroupNotFound)
	if !ok {
		return
	}
	var body struct {
		Accept *bool `json:"accept"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if body.Accept == nil {
		httpx.Error(w, r, invalid("accept", "Say whether you're coming."))
		return
	}
	if err := h.service.Respond(r.Context(), p, groupID, *body.Accept); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if !*body.Accept {
		httpx.JSON(w, http.StatusOK, map[string]any{"accepted": false})
		return
	}
	group, err := h.service.Group(r.Context(), p, groupID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"accepted": true, "group": group})
}

func (h *Handlers) leave(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	groupID, ok := pathID(w, r, "groupID", errGroupNotFound)
	if !ok {
		return
	}
	if err := h.service.Leave(r.Context(), p, groupID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"left": true})
}

func (h *Handlers) remind(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	groupID, ok := pathID(w, r, "groupID", errGroupNotFound)
	if !ok {
		return
	}
	userID, ok := pathID(w, r, "userID", apierr.New(404, "INVITE_NOT_FOUND", "That person isn't waiting on an invite from you."))
	if !ok {
		return
	}
	if err := h.service.Remind(r.Context(), p, groupID, userID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"reminded": true})
}

func (h *Handlers) sendTicket(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	groupID, ok := pathID(w, r, "groupID", errGroupNotFound)
	if !ok {
		return
	}
	var body struct {
		TicketID string `json:"ticketId"`
		UserID   string `json:"userId"`
		OnMe     bool   `json:"onMe"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	ticketID, err := bodyID(body.TicketID, "ticketId")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	userID, err := bodyID(body.UserID, "userId")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	group, err := h.service.SendTicket(r.Context(), p, groupID, SendInput{TicketID: ticketID, UserID: userID, OnMe: body.OnMe})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"group": group})
}

func (h *Handlers) onMe(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	shareID, ok := pathID(w, r, "shareID", errShareNotFound)
	if !ok {
		return
	}
	if err := h.service.OnMe(r.Context(), p, shareID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "on_me"})
}

func (h *Handlers) nudge(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	shareID, ok := pathID(w, r, "shareID", errShareNotFound)
	if !ok {
		return
	}
	if err := h.service.Nudge(r.Context(), p, shareID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"nudged": true})
}

func (h *Handlers) pay(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	shareID, ok := pathID(w, r, "shareID", errShareNotFound)
	if !ok {
		return
	}
	var body struct {
		ReturnURL string          `json:"returnUrl"`
		PayWith   payments.Choice `json:"payWith"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	payment, err := h.service.Pay(r.Context(), p, shareID, body.ReturnURL, body.PayWith)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"payment": payment})
}

func (h *Handlers) verify(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	shareID, ok := pathID(w, r, "shareID", errShareNotFound)
	if !ok {
		return
	}
	group, err := h.service.Verify(r.Context(), p, shareID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"group": group})
}
