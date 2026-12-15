package tickets

import (
	"io"
	"net/http"
	netmail "net/mail"
	"regexp"
	"strconv"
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
	limitCheckout = ratelimit.Rule{Name: "checkout", Max: 30, Per: 10 * time.Minute}
	limitVerify   = ratelimit.Rule{Name: "order_verify", Max: 60, Per: time.Minute}
	limitReceipt  = ratelimit.Rule{Name: "receipt_resend", Max: 10, Per: time.Hour}
	limitWebhook  = ratelimit.Rule{Name: "paystack_webhook", Max: 3000, Per: time.Minute}
	// Guessing codes one after another is what this stops.
	limitPromoCheck = ratelimit.Rule{Name: "promo_check", Max: 20, Per: 10 * time.Minute}
	// A desk looks up one code per person in front of it; far more is guessing.
	limitDeskLookup = ratelimit.Rule{Name: "desk_lookup", Max: 120, Per: time.Minute}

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
	// Paystack calls this; its signature is the authentication.
	router.With(h.limiter.ByIP(limitWebhook)).Post("/webhooks/paystack", h.webhook)
	h.resaleRoutes(router)

	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))
		r.With(h.limiter.Middleware(limitCheckout, principalKey)).Post("/events/{eventID}/checkout", h.checkout)
		r.Get("/orders/{orderID}", h.order)
		r.With(h.limiter.Middleware(limitVerify, principalKey)).Post("/orders/{orderID}/verify", h.verify)
		r.Post("/orders/{orderID}/cancel", h.cancel)
		r.Get("/me/tickets", h.wallet)
		r.Get("/me/orders", h.myOrders)
		r.With(h.limiter.Middleware(limitReceipt, principalKey)).Post("/orders/{orderID}/receipt", h.resendReceipt)
		r.Get("/tickets/{ticketID}", h.ticket)
		r.Post("/events/{eventID}/dates/{dateID}/waitlist", h.joinWaitlist)
		r.Delete("/events/{eventID}/dates/{dateID}/waitlist", h.leaveWaitlist)
		r.Get("/me/waitlists", h.myWaitlists)
		r.Get("/events/{eventID}/add-ons", h.addOns)
		r.Post("/tickets/{ticketID}/send", h.send)
		r.Get("/me/transfers", h.transfers)
		r.Post("/transfers/{transferID}/accept", h.accept)
		r.Post("/transfers/{transferID}/decline", h.decline)
		r.Post("/transfers/{transferID}/cancel", h.withdraw)
		r.Post("/events/{eventID}/cancel", h.cancelEvent)
		r.Post("/events/{eventID}/dates/{dateID}/cancel", h.cancelDate)
		r.Get("/events/{eventID}/cancel/preview", h.previewCancelEvent)
		r.Get("/events/{eventID}/dates/{dateID}/cancel/preview", h.previewCancelDate)
		r.Post("/events/{eventID}/announcements", h.announce)
		r.Put("/events/{eventID}/add-ons", h.setAddOns)
		r.Post("/events/{eventID}/add-ons/redeem", h.redeemAddOn)
		r.Get("/events/{eventID}/add-ons/fulfilment", h.fulfilment)
		r.Get("/tickets/{ticketID}/refund", h.previewPurchaseRefund)
		r.Post("/tickets/{ticketID}/refund", h.refundPurchase)
		r.With(h.limiter.Middleware(limitDeskLookup, principalKey)).Get("/events/{eventID}/tickets/lookup", h.lookUp)
		r.Get("/events/{eventID}/promo-codes", h.promoCodes)
		r.Post("/events/{eventID}/promo-codes", h.createPromo)
		r.Patch("/events/{eventID}/promo-codes/{promoID}", h.updatePromo)
		r.Delete("/events/{eventID}/promo-codes/{promoID}", h.deletePromo)
		r.With(h.limiter.Middleware(limitPromoCheck, principalKey)).Post("/events/{eventID}/promo-codes/check", h.checkPromo)
		r.With(h.limiter.Middleware(limitCheckout, principalKey)).Post("/tickets/{ticketID}/upgrade", h.upgrade)
		h.insightRoutes(r)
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

func (h *Handlers) checkout(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	var body CheckoutInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	body.DateID, body.TierID = strings.ToLower(body.DateID), strings.ToLower(body.TierID)
	if !uuidLike.MatchString(body.DateID) || !uuidLike.MatchString(body.TierID) {
		httpx.Error(w, r, errEventNotFound)
		return
	}
	// Send the same key when retrying a "Pay" tap, to get the same order back.
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		if !idempotencyKey.MatchString(key) {
			httpx.Error(w, r, invalid("Idempotency-Key", "Use 8 to 100 letters, numbers, dashes or underscores."))
			return
		}
		body.IdempotencyKey = key
	}
	order, err := h.service.Checkout(r.Context(), p, eventID, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"order": order})
}

func (h *Handlers) redeemAddOn(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errAddOnNotFound)
	if !ok {
		return
	}
	var body RedeemInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	body.OrderID, body.VariantID = strings.ToLower(body.OrderID), strings.ToLower(body.VariantID)
	if !uuidLike.MatchString(body.OrderID) || !uuidLike.MatchString(body.VariantID) {
		httpx.Error(w, r, errAddOnNotFound)
		return
	}
	redeemed, err := h.service.RedeemAddOn(r.Context(), p, eventID, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"addOn": redeemed})
}

func (h *Handlers) myOrders(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	limit := int32(20)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || value < 1 || value > 50 {
			httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "limit must be between 1 and 50."))
			return
		}
		limit = int32(value)
	}
	page, err := h.service.MyOrders(r.Context(), p, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) resendReceipt(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "orderID", errOrderNotFound)
	if !ok {
		return
	}
	if err := h.service.ResendReceipt(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"queued": true})
}

func (h *Handlers) order(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "orderID", errOrderNotFound)
	if !ok {
		return
	}
	order, err := h.service.Order(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"order": order})
}

func (h *Handlers) verify(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "orderID", errOrderNotFound)
	if !ok {
		return
	}
	order, err := h.service.Verify(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"order": order})
}

func (h *Handlers) cancel(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "orderID", errOrderNotFound)
	if !ok {
		return
	}
	order, err := h.service.Cancel(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"order": order})
}

func (h *Handlers) webhook(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		httpx.Error(w, r, apierr.BadRequest("INVALID_BODY", "That webhook couldn't be read."))
		return
	}
	if err := h.service.Webhook(r.Context(), raw, r.Header.Get("x-paystack-signature")); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"received": true})
}

func (h *Handlers) wallet(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	var upcoming bool
	switch r.URL.Query().Get("when") {
	case "", "upcoming":
		upcoming = true
	case "past":
	default:
		httpx.Error(w, r, invalid("when", "when is upcoming or past."))
		return
	}
	dates, err := h.service.Wallet(r.Context(), p, upcoming)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"dates": dates})
}

func (h *Handlers) ticket(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "ticketID", errTicketNotFound)
	if !ok {
		return
	}
	ticket, err := h.service.Ticket(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, ticket)
}

func (h *Handlers) upgrade(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "ticketID", errTicketNotFound)
	if !ok {
		return
	}
	var body struct {
		TierID    string          `json:"tierId"`
		ReturnURL string          `json:"returnUrl"`
		PayWith   payments.Choice `json:"payWith"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	tierID := strings.ToLower(body.TierID)
	if !uuidLike.MatchString(tierID) {
		httpx.Error(w, r, errTicketNotFound)
		return
	}
	order, err := h.service.Upgrade(r.Context(), p, id, tierID, body.ReturnURL, body.PayWith)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"order": order})
}

func eventFromPath(w http.ResponseWriter, r *http.Request) (auth.Principal, string, bool) {
	p, ok := caller(w, r)
	if !ok {
		return p, "", false
	}
	id, ok := pathID(w, r, "eventID", errEventNotFound)
	return p, id, ok
}

func (h *Handlers) addOns(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	addOns, err := h.service.AddOns(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"addOns": addOns})
}

func (h *Handlers) setAddOns(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	var body struct {
		AddOns []AddOnInput `json:"addOns"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	addOns, err := h.service.SetAddOns(r.Context(), p, id, body.AddOns)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"addOns": addOns})
}

func (h *Handlers) promoCodes(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	codes, err := h.service.PromoCodes(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"promoCodes": codes})
}

func (h *Handlers) createPromo(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	var body PromoInput
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	codes, err := h.service.CreatePromoCode(r.Context(), p, id, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"promoCodes": codes})
}

func (h *Handlers) updatePromo(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	promoID, ok := pathID(w, r, "promoID", errPromoInvalid)
	if !ok {
		return
	}
	var body PromoPatch
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	codes, err := h.service.UpdatePromoCode(r.Context(), p, id, promoID, body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"promoCodes": codes})
}

func (h *Handlers) deletePromo(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	promoID, ok := pathID(w, r, "promoID", errPromoInvalid)
	if !ok {
		return
	}
	codes, err := h.service.DeletePromoCode(r.Context(), p, id, promoID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"promoCodes": codes})
}

func (h *Handlers) checkPromo(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	var body struct {
		Code   string  `json:"code"`
		TierID *string `json:"tierId"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if body.TierID != nil {
		tier := strings.ToLower(*body.TierID)
		if !uuidLike.MatchString(tier) {
			httpx.Error(w, r, errEventNotFound)
			return
		}
		body.TierID = &tier
	}
	check, err := h.service.CheckPromo(r.Context(), p, id, body.Code, body.TierID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, check)
}

func (h *Handlers) joinWaitlist(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	dateID, ok := pathID(w, r, "dateID", errEventNotFound)
	if !ok {
		return
	}
	var body struct {
		Quantity int `json:"quantity"`
	}
	if r.ContentLength > 0 {
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	if err := h.service.JoinWaitlist(r.Context(), p, id, dateID, body.Quantity); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"onWaitlist": true})
}

func (h *Handlers) leaveWaitlist(w http.ResponseWriter, r *http.Request) {
	p, _, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	dateID, ok := pathID(w, r, "dateID", errEventNotFound)
	if !ok {
		return
	}
	if err := h.service.LeaveWaitlist(r.Context(), p, dateID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"onWaitlist": false})
}

func (h *Handlers) myWaitlists(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	items, err := h.service.MyWaitlists(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handlers) send(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "ticketID", errTicketNotFound)
	if !ok {
		return
	}
	var body struct {
		UserID string `json:"userId"`
		Handle string `json:"handle"`
		Email  string `json:"email"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if body.Email != "" {
		email := strings.ToLower(strings.TrimSpace(body.Email))
		parsed, err := netmail.ParseAddress(email)
		if err != nil || parsed.Address != email || len(email) > 254 || !strings.Contains(email[strings.LastIndex(email, "@")+1:], ".") {
			httpx.Error(w, r, invalid("email", "Enter a valid email address."))
			return
		}
		body.Email = email
	}
	if body.UserID != "" {
		body.UserID = strings.ToLower(body.UserID)
		if !uuidLike.MatchString(body.UserID) {
			httpx.Error(w, r, apierr.New(404, "USER_NOT_FOUND", "We couldn't find that person."))
			return
		}
	}
	if len(body.Handle) > 30 {
		httpx.Error(w, r, apierr.New(404, "USER_NOT_FOUND", "We couldn't find that person."))
		return
	}
	transferID, err := h.service.Send(r.Context(), p, id, Recipient{UserID: body.UserID, Handle: body.Handle, Email: body.Email})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]string{"transferId": transferID})
}

func (h *Handlers) transfers(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	list, err := h.service.Transfers(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": list})
}

func (h *Handlers) accept(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "transferID", errTransferNotFound)
	if !ok {
		return
	}
	ticketID, err := h.service.Accept(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	ticket, err := h.service.Ticket(r.Context(), p, ticketID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, ticket)
}

func (h *Handlers) decline(w http.ResponseWriter, r *http.Request)  { h.respond(w, r, "declined") }
func (h *Handlers) withdraw(w http.ResponseWriter, r *http.Request) { h.respond(w, r, "cancelled") }

func (h *Handlers) respond(w http.ResponseWriter, r *http.Request, status string) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r, "transferID", errTransferNotFound)
	if !ok {
		return
	}
	if err := h.service.Respond(r.Context(), p, id, status); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": status})
}

func (h *Handlers) cancelEvent(w http.ResponseWriter, r *http.Request) { h.callOff(w, r, false) }
func (h *Handlers) cancelDate(w http.ResponseWriter, r *http.Request)  { h.callOff(w, r, true) }

func (h *Handlers) previewCancelEvent(w http.ResponseWriter, r *http.Request) {
	h.previewCallOff(w, r, false)
}
func (h *Handlers) previewCancelDate(w http.ResponseWriter, r *http.Request) {
	h.previewCallOff(w, r, true)
}

func (h *Handlers) previewCallOff(w http.ResponseWriter, r *http.Request, oneDate bool) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	dateID := ""
	if oneDate {
		if dateID, ok = pathID(w, r, "dateID", errEventNotFound); !ok {
			return
		}
	}
	result, err := h.service.PreviewCancellation(r.Context(), p, id, dateID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}

func (h *Handlers) callOff(w http.ResponseWriter, r *http.Request, oneDate bool) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	dateID := ""
	if oneDate {
		if dateID, ok = pathID(w, r, "dateID", errEventNotFound); !ok {
			return
		}
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength > 0 {
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	result, err := h.service.CancelEvent(r.Context(), p, id, dateID, body.Reason)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}

func (h *Handlers) announce(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	var body struct {
		Message string  `json:"message"`
		DateID  *string `json:"dateId"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	dateID := ""
	if body.DateID != nil {
		dateID = strings.ToLower(*body.DateID)
		if !uuidLike.MatchString(dateID) {
			httpx.Error(w, r, apierr.New(404, "DATE_NOT_FOUND", "That date isn't part of this event."))
			return
		}
	}
	if err := h.service.Announce(r.Context(), p, id, dateID, body.Message); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]bool{"queued": true})
}
