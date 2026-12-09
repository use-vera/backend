package tickets

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

// EmailQueue queues an email inside the caller's transaction.
type EmailQueue interface {
	EnqueueEmail(ctx context.Context, tx pgx.Tx, message mail.Message) error
	EnqueueEmails(ctx context.Context, tx pgx.Tx, messages []mail.Message) error
}

func localTime(at time.Time, zone string) string {
	location, err := time.LoadLocation(zone)
	if err != nil {
		location = time.UTC
	}
	return at.In(location).Format("Mon 2 Jan, 3:04pm")
}

// ---- waitlist ----

func (s *Service) JoinWaitlist(ctx context.Context, viewer auth.Principal, eventID, dateID string, quantity int) error {
	if quantity == 0 {
		quantity = 1
	}
	if quantity < 1 || quantity > maxPerOrder {
		return invalid("quantity", "Wait for 1 to 10 tickets.")
	}
	row, err := s.queries.JoinWaitlist(ctx, ticketsdb.JoinWaitlistParams{EventID: eventID, DateID: dateID, UserID: viewer.UserID, Quantity: int16(quantity)}) // #nosec G115 -- 1..10
	if err != nil {
		return err
	}
	switch {
	case !row.Found:
		return errEventNotFound
	case !row.Joined:
		return apierr.Conflict("NOT_SOLD_OUT", "There are still tickets for this date. Buy one instead.")
	}
	return nil
}

func (s *Service) LeaveWaitlist(ctx context.Context, viewer auth.Principal, dateID string) error {
	return s.queries.LeaveWaitlist(ctx, ticketsdb.LeaveWaitlistParams{DateID: dateID, UserID: viewer.UserID})
}

// NotifyWaitlists emails people whose sold-out date has seats again. The
// worker runs it every minute; each person is told once.
func (s *Service) NotifyWaitlists(ctx context.Context) (int, error) {
	if s.emails == nil {
		return 0, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := s.queries.WithTx(tx).WaitlistToNotify(ctx)
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if err := s.emails.EnqueueEmail(ctx, tx, mail.WaitlistOpen(row.Email, row.EventName, localTime(row.StartsAt, row.Timezone))); err != nil {
			return 0, err
		}
	}
	return len(rows), tx.Commit(ctx)
}

// ---- receipts ----

// SendReceipts emails a receipt for every newly paid order. Checkout never
// waits on email; the worker sends them within a minute.
func (s *Service) SendReceipts(ctx context.Context) (int, error) {
	if s.emails == nil {
		return 0, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := s.queries.WithTx(tx).ReceiptsDue(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, row := range rows {
		if row.BuyerDeleted {
			continue
		}
		var lines []mail.ReceiptLine
		if row.Kind == "upgrade" {
			lines = append(lines, mail.ReceiptLine{Label: "Upgrade to " + row.TierName, AmountKobo: row.TotalKobo})
		} else {
			lines = append(lines, mail.ReceiptLine{Label: fmt.Sprintf("%d × %s", row.Quantity, row.TierName), AmountKobo: row.UnitTotalKobo * int64(row.Quantity)})
			if row.AddOnsKobo > 0 {
				lines = append(lines, mail.ReceiptLine{Label: "Extras", AmountKobo: row.AddOnsKobo})
			}
		}
		reference := ""
		if row.PaymentReference != nil {
			reference = *row.PaymentReference
		}
		message := mail.Receipt(row.Email, row.EventName, localTime(row.StartsAt, row.Timezone), strings.TrimSpace(row.Address), lines, row.TotalKobo, reference)
		if err := s.emails.EnqueueEmail(ctx, tx, message); err != nil {
			return 0, err
		}
		sent++
	}
	return sent, tx.Commit(ctx)
}
