package tickets

import (
	"net/http"
	"strings"

	"time"

	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/ratelimit"

	"github.com/go-chi/chi/v5"
)

var limitBid = ratelimit.Rule{Name: "resale_bid", Max: 60, Per: time.Hour}

func (h *Handlers) resaleRoutes(router chi.Router) {
	// Anyone can see what's for sale; signing in marks your own listings.
	router.With(auth.Optional(h.tokens, h.sessions)).Get("/events/{eventID}/resale", h.market)
	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))
		r.Get("/me/resale-offers", h.acceptedOffers)
		r.Get("/tickets/{ticketID}/resale", h.resaleOptions)
		r.Put("/tickets/{ticketID}/resale", h.listForResale)
		r.Delete("/tickets/{ticketID}/resale", h.takeDown)
		r.With(h.limiter.Middleware(limitBid, principalKey)).Post("/resale/{listingID}/bids", h.bid)
		r.Delete("/resale/{listingID}/bids/mine", h.withdrawBid)
		r.Post("/resale/{listingID}/bids/{bidID}/accept", h.acceptBid)
		r.Post("/resale/{listingID}/bids/{bidID}/reject", h.rejectBid)
		r.With(h.limiter.Middleware(limitCheckout, principalKey)).Post("/resale/{listingID}/checkout", h.buyResale)
	})
}

func (h *Handlers) market(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	dateID := strings.ToLower(r.URL.Query().Get("date"))
	if dateID != "" && !uuidLike.MatchString(dateID) {
		httpx.Error(w, r, errEventNotFound)
		return
	}
	var viewer *auth.Principal
	if p, signedIn := auth.From(r.Context()); signedIn {
		viewer = &p
	}
	items, err := h.service.Market(r.Context(), viewer, id, dateID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handlers) acceptedOffers(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	items, err := h.service.AcceptedOffers(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func ticketFromPath(w http.ResponseWriter, r *http.Request) (auth.Principal, string, bool) {
	p, ok := caller(w, r)
	if !ok {
		return p, "", false
	}
	id, ok := pathID(w, r, "ticketID", errTicketNotFound)
	return p, id, ok
}

func (h *Handlers) resaleOptions(w http.ResponseWriter, r *http.Request) {
	p, id, ok := ticketFromPath(w, r)
	if !ok {
		return
	}
	options, err := h.service.ResaleOptions(r.Context(), p, id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, options)
}

func (h *Handlers) listForResale(w http.ResponseWriter, r *http.Request) {
	p, id, ok := ticketFromPath(w, r)
	if !ok {
		return
	}
	var body struct {
		PriceKobo int64 `json:"priceKobo"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	options, err := h.service.ListForResale(r.Context(), p, id, body.PriceKobo)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, options)
}

func (h *Handlers) takeDown(w http.ResponseWriter, r *http.Request) {
	p, id, ok := ticketFromPath(w, r)
	if !ok {
		return
	}
	if err := h.service.TakeDown(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"listed": false})
}

func listingFromPath(w http.ResponseWriter, r *http.Request) (auth.Principal, string, bool) {
	p, ok := caller(w, r)
	if !ok {
		return p, "", false
	}
	id, ok := pathID(w, r, "listingID", errListingNotFound)
	return p, id, ok
}

func (h *Handlers) bid(w http.ResponseWriter, r *http.Request) {
	p, id, ok := listingFromPath(w, r)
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
	bidID, err := h.service.Bid(r.Context(), p, id, body.AmountKobo)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"bidId": bidID})
}

func (h *Handlers) withdrawBid(w http.ResponseWriter, r *http.Request) {
	p, id, ok := listingFromPath(w, r)
	if !ok {
		return
	}
	if err := h.service.WithdrawBid(r.Context(), p, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"withdrawn": true})
}

func (h *Handlers) acceptBid(w http.ResponseWriter, r *http.Request) {
	p, id, ok := listingFromPath(w, r)
	if !ok {
		return
	}
	bidID, ok := pathID(w, r, "bidID", apierr.NotFound("That offer isn't here."))
	if !ok {
		return
	}
	until, err := h.service.AcceptBid(r.Context(), p, id, bidID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"reservedUntil": until})
}

func (h *Handlers) rejectBid(w http.ResponseWriter, r *http.Request) {
	p, id, ok := listingFromPath(w, r)
	if !ok {
		return
	}
	bidID, ok := pathID(w, r, "bidID", apierr.NotFound("That offer isn't here."))
	if !ok {
		return
	}
	if err := h.service.RejectBid(r.Context(), p, id, bidID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"rejected": true})
}

func (h *Handlers) buyResale(w http.ResponseWriter, r *http.Request) {
	p, id, ok := listingFromPath(w, r)
	if !ok {
		return
	}
	var body struct {
		ReturnURL string          `json:"returnUrl"`
		PayWith   payments.Choice `json:"payWith"`
	}
	if r.ContentLength > 0 {
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !idempotencyKey.MatchString(key) {
		httpx.Error(w, r, invalid("Idempotency-Key", "Use 8 to 100 letters, numbers, dashes or underscores."))
		return
	}
	order, err := h.service.BuyResale(r.Context(), p, id, body.ReturnURL, key, body.PayWith)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"order": order})
}
