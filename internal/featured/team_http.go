package featured

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/admin"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
)

// TeamRoutes is the ads part of Vera's admin.
func (h *Handlers) TeamRoutes(guard *admin.Guard) func(chi.Router) {
	return func(router chi.Router) {
		router.Group(func(r chi.Router) {
			guard.Require(r)
			r.Get("/admin/ads", h.teamAds)
			r.Get("/admin/ads/settings", h.settings)
			r.Put("/admin/ads/settings/{format}", h.saveSettings)
			r.Get("/admin/ads/{bookingID}", h.teamAd)
			r.Post("/admin/ads/{bookingID}/review", h.review)
		})
	}
}

func (h *Handlers) teamAds(w http.ResponseWriter, r *http.Request) {
	showing := r.URL.Query().Get("show")
	if showing == "" {
		showing = "waiting"
	}
	items, totals, err := h.service.TeamAds(r.Context(), showing)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items, "totals": totals})
}

func (h *Handlers) answerTeamAd(w http.ResponseWriter, r *http.Request, id string) {
	ad, err := h.service.TeamAd(r.Context(), id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	insights, err := h.service.insights(r.Context(), ad.Ad)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"ad": ad, "insights": insights, "guidelines": guidelines})
}

func (h *Handlers) teamAd(w http.ResponseWriter, r *http.Request) {
	if _, id, ok := caller(w, r, "bookingID", errBookingNotFound); ok {
		h.answerTeamAd(w, r, id)
	}
}

func (h *Handlers) review(w http.ResponseWriter, r *http.Request) {
	_, id, ok := caller(w, r, "bookingID", errBookingNotFound)
	if !ok {
		return
	}
	var body struct {
		Decision string `json:"decision"`
		Note     string `json:"note"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if body.Decision != "approve" && body.Decision != "refuse" {
		httpx.Error(w, r, invalid("decision", "Approve or refuse."))
		return
	}
	if err := h.service.Review(r.Context(), admin.From(r.Context()).ID, id, body.Decision == "approve", body.Note); err != nil {
		httpx.Error(w, r, err)
		return
	}
	h.answerTeamAd(w, r, id)
}

func (h *Handlers) answerSettings(w http.ResponseWriter, r *http.Request) {
	formats, err := h.service.Settings(r.Context())
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"formats": formats, "lengths": lengths})
}

func (h *Handlers) settings(w http.ResponseWriter, r *http.Request) { h.answerSettings(w, r) }

func (h *Handlers) saveSettings(w http.ResponseWriter, r *http.Request) {
	var body FormatSettings
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := h.service.SaveSettings(r.Context(), admin.From(r.Context()).ID, strings.ToLower(chi.URLParam(r, "format")), body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	h.answerSettings(w, r)
}

// ---- the organizer's answers to a refusal ----

func (h *Handlers) replaceBanner(w http.ResponseWriter, r *http.Request) {
	p, id, ok := caller(w, r, "bookingID", errBookingNotFound)
	if !ok {
		return
	}
	var body struct {
		BannerUploadID string   `json:"bannerUploadId"`
		BannerPosition *float64 `json:"bannerPosition"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	h.answerBooking(w, r, func() (Booking, error) {
		return h.service.ReplaceBanner(r.Context(), p, id, body.BannerUploadID, body.BannerPosition)
	})
}

func (h *Handlers) giveBack(w http.ResponseWriter, r *http.Request) {
	var p auth.Principal
	p, id, ok := caller(w, r, "bookingID", errBookingNotFound)
	if !ok {
		return
	}
	h.answerBooking(w, r, func() (Booking, error) { return h.service.GiveBack(r.Context(), p, id) })
}

func (h *Handlers) answerBooking(w http.ResponseWriter, r *http.Request, do func() (Booking, error)) {
	booking, err := do()
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"booking": booking})
}
