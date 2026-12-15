package vendors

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
	limitInvite  = ratelimit.Rule{Name: "stall_invite", Max: 60, Per: time.Hour}
	limitRequest = ratelimit.Rule{Name: "stall_request", Max: 20, Per: time.Hour}
	limitPay     = ratelimit.Rule{Name: "stall_pay", Max: 20, Per: time.Hour}
	limitOrder   = ratelimit.Rule{Name: "stall_order", Max: 30, Per: time.Hour}
	// Looking for a code is how a vendor hands over; guessing them isn't.
	limitCollect   = ratelimit.Rule{Name: "stall_collect", Max: 60, Per: time.Minute}
	limitOrderPoll = ratelimit.Rule{Name: "stall_order_verify", Max: 30, Per: time.Minute}
	limitEdit      = ratelimit.Rule{Name: "vendor_edit", Max: 120, Per: time.Hour}
	uuidLike       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	stallActions   = map[string]bool{"accept": true, "decline": true, "approve": true, "cancel": true, "withdraw": true, "remove": true}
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
		edit := h.limiter.Middleware(limitEdit, principalKey)

		// A vendor's own business.
		r.Get("/me/vendor", h.myVendor)
		r.With(edit).Put("/me/vendor", h.saveVendor)
		r.With(edit).Post("/me/vendor/items", h.addItem)
		r.With(edit).Patch("/me/vendor/items/{itemID}", h.updateItem)
		r.With(edit).Delete("/me/vendor/items/{itemID}", h.removeItem)
		r.Get("/me/vendor/stalls", h.myStalls)
		r.Get("/vendor-events", h.openEvents)
		r.Get("/vendor-events/{eventID}", h.openEvent)
		r.With(h.limiter.Middleware(limitRequest, principalKey)).Post("/events/{eventID}/stall-requests", h.request)

		// The directory organisers search.
		r.Get("/vendors", h.directory)
		r.Get("/vendors/{vendorID}", h.profile)
		r.Put("/vendors/{vendorID}/shortlist", h.shortlist(true))
		r.Delete("/vendors/{vendorID}/shortlist", h.shortlist(false))

		// An event's stalls, for its organiser.
		r.Get("/events/{eventID}/stall-plan", h.plan)
		r.With(edit).Put("/events/{eventID}/stall-plan", h.savePlan)
		r.Get("/events/{eventID}/stalls", h.eventStalls)
		r.With(h.limiter.Middleware(limitInvite, principalKey)).Post("/events/{eventID}/stalls", h.invite)

		// Ordering, for people with a ticket.
		r.Get("/events/{eventID}/menu", h.eventMenu)
		r.Get("/stalls/{stallID}/menu", h.stallMenu)
		r.With(h.limiter.Middleware(limitOrder, principalKey)).Post("/stalls/{stallID}/orders", h.order)
		r.Get("/me/stall-orders", h.myOrders)
		r.Get("/stall-orders/{orderID}", h.getOrder)
		r.With(h.limiter.Middleware(limitOrderPoll, principalKey)).Post("/stall-orders/{orderID}/verify", h.verifyOrder)
		r.Post("/stall-orders/{orderID}/cancel", h.cancelOrder)
		r.With(h.limiter.Middleware(limitOrder, principalKey)).Post("/stall-orders/{orderID}/pay", h.payOrder)

		// The vendor's side on the day.
		r.Get("/stalls/{stallID}/desk", h.desk)
		r.Put("/stalls/{stallID}/open", h.setOpen)
		r.Put("/stalls/{stallID}/menu/{itemID}", h.changeMenu)
		r.Get("/stalls/{stallID}/orders", h.stallOrders)
		r.With(h.limiter.Middleware(limitCollect, principalKey)).Post("/stalls/{stallID}/collect", h.collect)
		r.Post("/stall-orders/{orderID}/{action}", h.moveOrder)

		// One stall, for either side.
		r.Get("/stalls/{stallID}", h.stall)
		r.With(h.limiter.Middleware(limitPay, principalKey)).Post("/stalls/{stallID}/pay", h.pay)
		r.Post("/stalls/{stallID}/verify", h.verify)
		r.With(edit).Post("/stalls/{stallID}/{action}", h.act)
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

func pathID(w http.ResponseWriter, r *http.Request, name string, notFound error) (string, bool) {
	id := strings.ToLower(chi.URLParam(r, name))
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, notFound)
		return "", false
	}
	return id, true
}

func respond(w http.ResponseWriter, r *http.Request, status int, body any, err error) {
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, status, body)
}

func (h *Handlers) myVendor(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	page, err := h.service.MyVendor(r.Context(), p)
	respond(w, r, http.StatusOK, page, err)
}

func (h *Handlers) saveVendor(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	var body VendorInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	vendor, err := h.service.SaveMyVendor(r.Context(), p, body)
	respond(w, r, http.StatusOK, map[string]any{"vendor": vendor}, err)
}

func (h *Handlers) addItem(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	var body ItemInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	item, err := h.service.AddItem(r.Context(), p, body)
	respond(w, r, http.StatusCreated, map[string]any{"item": item}, err)
}

func (h *Handlers) updateItem(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "itemID", errItemNotFound)
	if !ok {
		return
	}
	var body ItemInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	item, err := h.service.UpdateItem(r.Context(), p, id, body)
	respond(w, r, http.StatusOK, map[string]any{"item": item}, err)
}

func (h *Handlers) removeItem(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "itemID", errItemNotFound)
	if !ok {
		return
	}
	err := h.service.RemoveItem(r.Context(), p, id)
	respond(w, r, http.StatusOK, map[string]bool{"removed": true}, err)
}

func (h *Handlers) myStalls(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	items, err := h.service.MyStalls(r.Context(), p)
	respond(w, r, http.StatusOK, map[string]any{"items": items}, err)
}

func (h *Handlers) openEvents(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	items, err := h.service.OpenEvents(r.Context(), p)
	respond(w, r, http.StatusOK, map[string]any{"items": items}, err)
}

func (h *Handlers) openEvent(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	page, err := h.service.OpenEventPage(r.Context(), p, eventID)
	respond(w, r, http.StatusOK, page, err)
}

func (h *Handlers) request(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	var body RequestInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	stall, err := h.service.Request(r.Context(), p, eventID, body)
	respond(w, r, http.StatusCreated, map[string]any{"stall": stall}, err)
}

func (h *Handlers) directory(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	page, _ := strconv.Atoi(query.Get("page"))
	out, err := h.service.Search(r.Context(), p, DirectoryQuery{
		Q: query.Get("q"), Category: query.Get("category"), City: query.Get("city"),
		ShortlistOnly: query.Get("shortlisted") == "true", Page: page,
	})
	respond(w, r, http.StatusOK, out, err)
}

func (h *Handlers) profile(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "vendorID", errVendorNotFound)
	if !ok {
		return
	}
	page, err := h.service.Profile(r.Context(), p, id)
	respond(w, r, http.StatusOK, page, err)
}

func (h *Handlers) shortlist(on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := caller(w, r)
		if !ok {
			return
		}
		id, ok := pathID(w, r, "vendorID", errVendorNotFound)
		if !ok {
			return
		}
		err := h.service.Shortlist(r.Context(), p, id, on)
		respond(w, r, http.StatusOK, map[string]bool{"shortlisted": on}, err)
	}
}

func (h *Handlers) plan(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	plan, err := h.service.Plan(r.Context(), p, eventID)
	respond(w, r, http.StatusOK, plan, err)
}

func (h *Handlers) savePlan(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	var body PlanInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	plan, err := h.service.SavePlan(r.Context(), p, eventID, body)
	respond(w, r, http.StatusOK, plan, err)
}

func (h *Handlers) eventStalls(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	items, err := h.service.EventStalls(r.Context(), p, eventID)
	respond(w, r, http.StatusOK, map[string]any{"items": items}, err)
}

func (h *Handlers) invite(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	var body InviteInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	stall, err := h.service.Invite(r.Context(), p, eventID, body)
	respond(w, r, http.StatusCreated, map[string]any{"stall": stall}, err)
}

func (h *Handlers) stall(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "stallID", errStallNotFound)
	if !ok {
		return
	}
	stall, err := h.service.Get(r.Context(), p, id)
	respond(w, r, http.StatusOK, map[string]any{"stall": stall}, err)
}

func (h *Handlers) pay(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "stallID", errStallNotFound)
	if !ok {
		return
	}
	var body PayInput
	if r.ContentLength > 0 {
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	stall, err := h.service.Pay(r.Context(), p, id, body)
	respond(w, r, http.StatusOK, map[string]any{"stall": stall}, err)
}

func (h *Handlers) verify(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "stallID", errStallNotFound)
	if !ok {
		return
	}
	stall, err := h.service.Verify(r.Context(), p, id)
	respond(w, r, http.StatusOK, map[string]any{"stall": stall}, err)
}

func (h *Handlers) act(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "stallID", errStallNotFound)
	if !ok {
		return
	}
	action := chi.URLParam(r, "action")
	if !stallActions[action] {
		httpx.Error(w, r, apierr.New(404, "NOT_FOUND", "That address doesn't exist."))
		return
	}
	var body ActionInput
	if r.ContentLength > 0 {
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	stall, err := h.service.Act(r.Context(), p, id, action, body)
	respond(w, r, http.StatusOK, map[string]any{"stall": stall}, err)
}
