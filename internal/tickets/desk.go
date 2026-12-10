package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

// The extras desk: what an event's extras have sold and how many are handed
// over, and a ticket looked up by its code to hand them over, without
// checking it in. For the organizer and door staff.

type FulfilmentItem struct {
	AddOnID     string `json:"addOnId"`
	VariantID   string `json:"variantId"`
	Name        string `json:"name"`
	Variant     string `json:"variant"`
	Redemption  string `json:"redemption"`
	Sold        int32  `json:"sold"`
	Collected   int32  `json:"collected"`
	Outstanding int32  `json:"outstanding"`
}

type DeskAddOn struct {
	OrderID    string `json:"orderId"`
	VariantID  string `json:"variantId"`
	AddOnID    string `json:"addOnId"`
	Name       string `json:"name"`
	Variant    string `json:"variant"`
	Redemption string `json:"redemption"`
	Location   string `json:"location"`
	Quantity   int16  `json:"quantity"`
	Redeemed   int16  `json:"redeemed"`
}

type DeskTicket struct {
	TicketID   string      `json:"ticketId"`
	Code       string      `json:"code"`
	Status     string      `json:"status"`
	OrderID    string      `json:"orderId"`
	DateID     string      `json:"dateId"`
	StartsAt   time.Time   `json:"startsAt"`
	DateStatus string      `json:"dateStatus"`
	UsedAt     *time.Time  `json:"usedAt"`
	TierName   string      `json:"tierName"`
	Name       string      `json:"name"`
	AvatarURL  string      `json:"avatarUrl"`
	AddOns     []DeskAddOn `json:"addOns"`
}

var errDeskTicketNotFound = apierr.New(http.StatusNotFound, "TICKET_NOT_FOUND", "No ticket with that code for this event.")

func (s *Service) requireDesk(ctx context.Context, user auth.Principal, eventID string) error {
	allowed, err := s.queries.DeskAccess(ctx, ticketsdb.DeskAccessParams{UserID: user.UserID, EventID: eventID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errEventNotFound
	case err != nil:
		return err
	case !allowed:
		return apierr.Forbidden("Only the organizer and door staff can see this.")
	}
	return nil
}

// Fulfilment lists each extra's sold, collected and still-to-collect counts.
// Two queries.
func (s *Service) Fulfilment(ctx context.Context, user auth.Principal, eventID, dateID string) ([]FulfilmentItem, error) {
	if err := s.requireDesk(ctx, user, eventID); err != nil {
		return nil, err
	}
	params := ticketsdb.AddOnFulfilmentParams{EventID: eventID}
	if dateID != "" {
		params.DateID = &dateID
	}
	rows, err := s.queries.AddOnFulfilment(ctx, params)
	if err != nil {
		return nil, err
	}
	items := make([]FulfilmentItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, FulfilmentItem{AddOnID: row.AddOnID, VariantID: row.VariantID, Name: row.Name, Variant: row.Variant,
			Redemption: row.Redemption, Sold: row.Sold, Collected: row.Collected, Outstanding: max(row.Sold-row.Collected, 0)})
	}
	return items, nil
}

// LookUp finds a ticket by its typed code without checking it in. Two queries.
func (s *Service) LookUp(ctx context.Context, user auth.Principal, eventID, code string) (DeskTicket, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" || len(code) > 40 {
		return DeskTicket{}, errDeskTicketNotFound
	}
	if err := s.requireDesk(ctx, user, eventID); err != nil {
		return DeskTicket{}, err
	}
	row, err := s.queries.DeskLookup(ctx, ticketsdb.DeskLookupParams{EventID: eventID, Code: code})
	if errors.Is(err, pgx.ErrNoRows) {
		return DeskTicket{}, errDeskTicketNotFound
	}
	if err != nil {
		return DeskTicket{}, err
	}
	ticket := DeskTicket{TicketID: row.ID, Code: row.Code, Status: row.Status, OrderID: row.OrderID, DateID: row.DateID,
		StartsAt: row.StartsAt, DateStatus: row.DateStatus, UsedAt: row.UsedAt, TierName: row.TierName, Name: row.Name,
		AvatarURL: row.AvatarUrl, AddOns: []DeskAddOn{}}
	if err := json.Unmarshal(row.AddOns, &ticket.AddOns); err != nil {
		return DeskTicket{}, fmt.Errorf("tickets: reading desk add-ons: %w", err)
	}
	return ticket, nil
}

func (h *Handlers) fulfilment(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	dateID := strings.ToLower(r.URL.Query().Get("date"))
	if dateID != "" && !uuidLike.MatchString(dateID) {
		httpx.Error(w, r, invalid("date", "Not a date of this event."))
		return
	}
	items, err := h.service.Fulfilment(r.Context(), p, id, dateID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handlers) lookUp(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	ticket, err := h.service.LookUp(r.Context(), p, id, r.URL.Query().Get("code"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"ticket": ticket})
}
