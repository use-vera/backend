package tickets

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

// An organizer refunds a purchase from one of its tickets: every ticket
// bought with it stops working and the whole payment goes back, like a
// cancellation's refund. A purchase someone resold or listed can't be, since
// another person paid for those tickets.

type PurchaseRefund struct {
	OrderID    string `json:"orderId"`
	BuyerName  string `json:"buyerName"`
	Tickets    int32  `json:"tickets"`
	RefundKobo int64  `json:"refundKobo"`
	// CostKobo is what Paystack keeps from the refund, which the organizer bears.
	CostKobo int64 `json:"costKobo"`
}

func (s *Service) checkPurchaseRefund(ctx context.Context, organizer auth.Principal, ticketID string) (ticketsdb.PurchaseRefundCheckRow, error) {
	row, err := s.queries.PurchaseRefundCheck(ctx, ticketID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.OrganizerID != organizer.UserID) {
		return row, errTicketNotFound
	}
	if err != nil {
		return row, err
	}
	switch {
	case row.Refunded || row.Status == "refunded":
		return row, apierr.Conflict("ALREADY_REFUNDED", "This purchase has been refunded already.")
	case row.Status != "paid" || row.Kind != "purchase":
		return row, apierr.Conflict("NOT_REFUNDABLE", "Only a paid purchase can be refunded.")
	case row.DateStatus != "scheduled":
		return row, apierr.Conflict("DATE_CANCELLED", "This date was called off; its tickets were refunded then.")
	case !row.EndsAt.After(s.now()):
		// The money may be settled and withdrawn by now.
		return row, apierr.Conflict("DATE_OVER", "This date is over, so its sales can't be refunded here.")
	case row.Resale:
		return row, apierr.Conflict("RESALE_ACTIVE", "Some of these tickets are listed or were resold, so they can't be refunded.")
	}
	return row, nil
}

// PreviewPurchaseRefund is what refunding would mean, for the confirm step. One query.
func (s *Service) PreviewPurchaseRefund(ctx context.Context, organizer auth.Principal, ticketID string) (PurchaseRefund, error) {
	row, err := s.checkPurchaseRefund(ctx, organizer, ticketID)
	if err != nil {
		return PurchaseRefund{}, err
	}
	return PurchaseRefund{OrderID: row.OrderID, BuyerName: row.BuyerName, Tickets: row.AllTickets, RefundKobo: row.TotalKobo, CostKobo: row.ProcessorFeeKobo}, nil
}

// RefundPurchase refunds the whole purchase a ticket came from. Two queries
// and the email, in one transaction.
func (s *Service) RefundPurchase(ctx context.Context, organizer auth.Principal, ticketID string) (PurchaseRefund, error) {
	row, err := s.checkPurchaseRefund(ctx, organizer, ticketID)
	if err != nil {
		return PurchaseRefund{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PurchaseRefund{}, err
	}
	defer tx.Rollback(ctx)
	done, err := s.queries.WithTx(tx).RefundPurchase(ctx, row.OrderID)
	if err != nil {
		return PurchaseRefund{}, err
	}
	if done.Found == 0 {
		// Refunded or changed between the check and now.
		return PurchaseRefund{}, apierr.Conflict("ALREADY_REFUNDED", "This purchase has been refunded already.")
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: organizer.UserID, Action: "order.refunded", SubjectType: "order", SubjectID: row.OrderID,
		Metadata: map[string]any{"ticketId": ticketID, "tickets": done.Tickets, "refundKobo": done.RefundKobo}}); err != nil {
		return PurchaseRefund{}, err
	}
	if s.emails != nil {
		amount := ""
		if done.RefundKobo > 0 {
			amount = mail.Naira(done.RefundKobo)
		}
		message := mail.PurchaseRefunded(row.BuyerEmail, row.EventName, localTime(row.StartsAt, row.Timezone), amount, int(row.AllTickets))
		if err := s.emails.EnqueueEmail(ctx, tx, message); err != nil {
			return PurchaseRefund{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return PurchaseRefund{}, err
	}
	return PurchaseRefund{OrderID: row.OrderID, BuyerName: row.BuyerName, Tickets: done.Tickets, RefundKobo: done.RefundKobo, CostKobo: row.ProcessorFeeKobo}, nil
}

func (h *Handlers) previewPurchaseRefund(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	ticketID, ok := pathID(w, r, "ticketID", errTicketNotFound)
	if !ok {
		return
	}
	preview, err := h.service.PreviewPurchaseRefund(r.Context(), p, ticketID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"refund": preview})
}

func (h *Handlers) refundPurchase(w http.ResponseWriter, r *http.Request) {
	p, ok := caller(w, r)
	if !ok {
		return
	}
	ticketID, ok := pathID(w, r, "ticketID", errTicketNotFound)
	if !ok {
		return
	}
	refund, err := h.service.RefundPurchase(r.Context(), p, ticketID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"refund": refund})
}
