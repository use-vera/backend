package tickets

import (
	"context"
	"fmt"
	"github.com/use-vera/backend/internal/notify"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

// EmailQueue queues an email inside the caller's transaction.
// Notifier tells people what happened, inside the change's transaction.
type Notifier interface {
	Send(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) (int, error)
}

// notify sends through the notifier when there is one.
func (s *Service) notify(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) error {
	if s.notifier == nil {
		return nil
	}
	_, err := s.notifier.Send(ctx, tx, notifications...)
	return err
}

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

// WaitlistEntry is one date someone is waiting on. Position is their place
// in line, or null once they've been told seats came back.
type WaitlistEntry struct {
	EventID    string     `json:"eventId"`
	DateID     string     `json:"dateId"`
	EventName  string     `json:"eventName"`
	StartsAt   time.Time  `json:"startsAt"`
	Quantity   int16      `json:"quantity"`
	Status     string     `json:"status"`
	Position   *int32     `json:"position"`
	JoinedAt   time.Time  `json:"joinedAt"`
	NotifiedAt *time.Time `json:"notifiedAt"`
}

// MyWaitlists lists the coming dates someone is waiting on, soonest first.
func (s *Service) MyWaitlists(ctx context.Context, viewer auth.Principal) ([]WaitlistEntry, error) {
	rows, err := s.queries.MyWaitlists(ctx, viewer.UserID)
	if err != nil {
		return nil, err
	}
	out := make([]WaitlistEntry, 0, len(rows))
	for _, row := range rows {
		entry := WaitlistEntry{EventID: row.EventID, DateID: row.DateID, EventName: row.EventName, StartsAt: row.StartsAt,
			Quantity: row.Quantity, Status: "waiting", JoinedAt: row.CreatedAt, NotifiedAt: row.NotifiedAt}
		if row.NotifiedAt != nil {
			entry.Status = "notified"
		} else {
			position := row.Position
			entry.Position = &position
		}
		out = append(out, entry)
	}
	return out, nil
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
		when := localTime(row.StartsAt, row.Timezone)
		if err := s.emails.EnqueueEmail(ctx, tx, mail.WaitlistOpen(row.Email, row.EventName, when)); err != nil {
			return 0, err
		}
		if err := s.notify(ctx, tx, notify.Notification{
			UserID: row.UserID, EventID: row.EventID, Kind: notify.KindWaitlistOpen,
			Title: row.EventName, Body: "Tickets are back for " + when + ". Get yours before they go.",
			Data: map[string]string{"dateId": row.DateID},
		}); err != nil {
			return 0, err
		}
	}
	return len(rows), tx.Commit(ctx)
}

// NotifyWaitlistResales tells people waiting on a sold-out date that resale
// tickets for it just went up. Everyone waiting hears, not just the front of
// the queue: a listing goes to whoever buys it first. In the inbox and by
// push only; email is kept for seats coming back.
func (s *Service) NotifyWaitlistResales(ctx context.Context) (int, error) {
	if s.notifier == nil {
		return 0, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := s.queries.WithTx(tx).WaitlistResaleToNotify(ctx)
	if err != nil {
		return 0, err
	}
	notifications := make([]notify.Notification, 0, len(rows))
	for _, row := range rows {
		what := "A resale ticket is up"
		if row.Fresh > 1 {
			what = fmt.Sprintf("%d resale tickets are up", row.Fresh)
		}
		notifications = append(notifications, notify.Notification{
			UserID: row.UserID, EventID: row.EventID, Kind: notify.KindWaitlistResale,
			Title: row.EventName, Body: what + " for " + localTime(row.StartsAt, row.Timezone) + ". The first to pay gets it.",
			Data: map[string]string{"eventId": row.EventID, "dateId": row.DateID},
		})
	}
	if err := s.notify(ctx, tx, notifications...); err != nil {
		return 0, err
	}
	return len(rows), tx.Commit(ctx)
}

// NotifySavedResales tells people who saved an event that's sold out that
// resale tickets for it went up: saving an event watches it. In the inbox
// and by push (the watches switch), at most hourly, never by email.
func (s *Service) NotifySavedResales(ctx context.Context) (int, error) {
	if s.notifier == nil {
		return 0, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := s.queries.WithTx(tx).SavedResaleToNotify(ctx)
	if err != nil {
		return 0, err
	}
	notifications := make([]notify.Notification, 0, len(rows))
	for _, row := range rows {
		what := "A resale ticket is up"
		if row.Fresh > 1 {
			what = fmt.Sprintf("%d resale tickets are up", row.Fresh)
		}
		notifications = append(notifications, notify.Notification{
			UserID: row.UserID, EventID: row.EventID, Kind: notify.KindSavedResale,
			Title: row.EventName, Body: "It's sold out, but " + strings.ToLower(what[:1]) + what[1:] + " for " + localTime(row.StartsAt, row.Timezone) + ". The first to pay gets it.",
			Data: map[string]string{"eventId": row.EventID, "dateId": row.DateID},
		})
	}
	if err := s.notify(ctx, tx, notifications...); err != nil {
		return 0, err
	}
	return len(rows), tx.Commit(ctx)
}

// ---- entry codes ----

// SendTicketCodes emails people their entry codes in the hour before a date
// starts, for when they can't open the app at the door. One email per person
// and date, with every ticket they hold for it.
func (s *Service) SendTicketCodes(ctx context.Context) (int, error) {
	if s.emails == nil {
		return 0, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := s.queries.WithTx(tx).TicketCodesDue(ctx)
	if err != nil {
		return 0, err
	}
	var messages []mail.Message
	for start := 0; start < len(rows); {
		first := rows[start]
		var codes []mail.TicketCode
		end := start
		for ; end < len(rows) && rows[end].DateID == first.DateID && rows[end].HolderID == first.HolderID; end++ {
			row := rows[end]
			barcode, err := s.Barcode(row.ID, row.DateID, row.BarcodeVersion)
			if err != nil {
				return 0, err
			}
			codes = append(codes, mail.TicketCode{Code: row.Code, Barcode: barcode, TierName: row.TierName, AttendeeName: row.AttendeeName})
		}
		message, err := mail.TicketCodes(first.Email, first.EventName, localTime(first.StartsAt, first.Timezone), first.Address, codes)
		if err != nil {
			return 0, err
		}
		messages = append(messages, message)
		start = end
	}
	if len(messages) == 0 {
		return 0, nil
	}
	if err := s.emails.EnqueueEmails(ctx, tx, messages); err != nil {
		return 0, err
	}
	return len(messages), tx.Commit(ctx)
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
