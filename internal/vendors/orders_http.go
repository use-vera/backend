package vendors

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
)

var (
	idempotencyKey = regexp.MustCompile(`^[A-Za-z0-9_-]{8,100}$`)
	orderMoves     = map[string]bool{"start": true, "ready": true, "refund": true}
)

// withID runs a handler for the signed-in caller and one id in the path.
func withID(name string, notFound error, run func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := caller(w, r)
		if !ok {
			return
		}
		id, ok := pathID(w, r, name, notFound)
		if !ok {
			return
		}
		run(w, r, p, id)
	}
}

func (h *Handlers) eventMenu(w http.ResponseWriter, r *http.Request) {
	withID("eventID", errEventNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		stalls, err := h.service.EventMenu(r.Context(), p, id)
		respond(w, r, http.StatusOK, map[string]any{"stalls": stalls}, err)
	})(w, r)
}

func (h *Handlers) stallMenu(w http.ResponseWriter, r *http.Request) {
	withID("stallID", errStallNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		menu, err := h.service.Menu(r.Context(), p, id)
		respond(w, r, http.StatusOK, menu, err)
	})(w, r)
}

func (h *Handlers) order(w http.ResponseWriter, r *http.Request) {
	withID("stallID", errStallNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if key != "" && !idempotencyKey.MatchString(key) {
			httpx.Error(w, r, invalid("Idempotency-Key", "Idempotency-Key is 8 to 100 letters, digits, - or _."))
			return
		}
		var body OrderInput
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
		order, err := h.service.Order(r.Context(), p, id, body, key)
		respond(w, r, http.StatusCreated, map[string]any{"order": order}, err)
	})(w, r)
}

func (h *Handlers) myOrders(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	eventID := strings.ToLower(r.URL.Query().Get("eventId"))
	if eventID != "" && !uuidLike.MatchString(eventID) {
		httpx.Error(w, r, errEventNotFound)
		return
	}
	items, err := h.service.MyOrders(r.Context(), p, eventID)
	respond(w, r, http.StatusOK, map[string]any{"items": items}, err)
}

func (h *Handlers) getOrder(w http.ResponseWriter, r *http.Request) {
	withID("orderID", errOrderNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		order, err := h.service.GetOrder(r.Context(), p, id)
		respond(w, r, http.StatusOK, map[string]any{"order": order}, err)
	})(w, r)
}

func (h *Handlers) verifyOrder(w http.ResponseWriter, r *http.Request) {
	withID("orderID", errOrderNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		order, err := h.service.VerifyOrder(r.Context(), p, id)
		respond(w, r, http.StatusOK, map[string]any{"order": order}, err)
	})(w, r)
}

func (h *Handlers) payOrder(w http.ResponseWriter, r *http.Request) {
	withID("orderID", errOrderNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		var body PayInput
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
		order, err := h.service.PayOrder(r.Context(), p, id, body)
		respond(w, r, http.StatusOK, map[string]any{"order": order}, err)
	})(w, r)
}

func (h *Handlers) cancelOrder(w http.ResponseWriter, r *http.Request) {
	withID("orderID", errOrderNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		order, err := h.service.CancelOrder(r.Context(), p, id)
		respond(w, r, http.StatusOK, map[string]any{"order": order}, err)
	})(w, r)
}

func (h *Handlers) desk(w http.ResponseWriter, r *http.Request) {
	withID("stallID", errStallNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		desk, err := h.service.Desk(r.Context(), p, id)
		respond(w, r, http.StatusOK, desk, err)
	})(w, r)
}

func (h *Handlers) setOpen(w http.ResponseWriter, r *http.Request) {
	withID("stallID", errStallNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		var body struct {
			Open bool `json:"open"`
		}
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
		desk, err := h.service.SetOpen(r.Context(), p, id, body.Open)
		respond(w, r, http.StatusOK, desk, err)
	})(w, r)
}

func (h *Handlers) changeMenu(w http.ResponseWriter, r *http.Request) {
	withID("stallID", errStallNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		itemID, ok := pathID(w, r, "itemID", errItemNotFound)
		if !ok {
			return
		}
		var body MenuChange
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
		desk, err := h.service.ChangeMenu(r.Context(), p, id, itemID, body)
		respond(w, r, http.StatusOK, desk, err)
	})(w, r)
}

func (h *Handlers) stallOrders(w http.ResponseWriter, r *http.Request) {
	withID("stallID", errStallNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		items, err := h.service.StallOrders(r.Context(), p, id, r.URL.Query().Get("done") == "true")
		respond(w, r, http.StatusOK, map[string]any{"items": items}, err)
	})(w, r)
}

func (h *Handlers) collect(w http.ResponseWriter, r *http.Request) {
	withID("stallID", errStallNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		var body struct {
			Code string `json:"code"`
		}
		if err := httpx.DecodeJSON(r, &body); err != nil {
			httpx.Error(w, r, err)
			return
		}
		order, err := h.service.Collect(r.Context(), p, id, body.Code)
		respond(w, r, http.StatusOK, map[string]any{"order": order}, err)
	})(w, r)
}

func (h *Handlers) moveOrder(w http.ResponseWriter, r *http.Request) {
	withID("orderID", errOrderNotFound, func(w http.ResponseWriter, r *http.Request, p auth.Principal, id string) {
		action := chi.URLParam(r, "action")
		if !orderMoves[action] {
			httpx.Error(w, r, apierr.New(404, "NOT_FOUND", "That address doesn't exist."))
			return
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
		order, err := h.service.MoveOrder(r.Context(), p, id, action, body.Reason)
		respond(w, r, http.StatusOK, map[string]any{"order": order}, err)
	})(w, r)
}
