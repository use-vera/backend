package tickets

import (
	"context"
	"errors"
	"github.com/use-vera/backend/internal/notify"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

// ---- sending tickets ----

var errTransferNotFound = apierr.New(404, "TRANSFER_NOT_FOUND", "That offer isn't open any more.")

// Send offers a ticket to someone by id or @handle. It stays the sender's
// until they accept, and can be used at the door until then.
// Recipient is who a ticket goes to: one of an account id, a handle, or an
// email address (which may not have an account yet).
type Recipient struct {
	UserID, Handle, Email string
}

func (s *Service) Send(ctx context.Context, sender auth.Principal, ticketID string, to Recipient) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	transferID, err := s.send(ctx, tx, sender, ticketID, to)
	if err != nil {
		return "", err
	}
	return transferID, tx.Commit(ctx)
}

// SendWithin offers a ticket inside the caller's transaction, for a feature
// that records something with the offer (a Together share).
func (s *Service) SendWithin(ctx context.Context, tx pgx.Tx, sender auth.Principal, ticketID, toUserID, toHandle string) (string, error) {
	return s.send(ctx, tx, sender, ticketID, Recipient{UserID: toUserID, Handle: toHandle})
}

func (s *Service) send(ctx context.Context, tx pgx.Tx, sender auth.Principal, ticketID string, to Recipient) (string, error) {
	params := ticketsdb.SendTicketParams{TicketID: ticketID, FromUserID: sender.UserID}
	switch {
	case to.UserID != "":
		params.ToUserID = &to.UserID
	case to.Handle != "":
		handle := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(to.Handle), "@"))
		params.ToHandle = &handle
	case to.Email != "":
		email := strings.ToLower(strings.TrimSpace(to.Email))
		params.ToEmail = &email
	default:
		return "", invalid("to", "Say who to send it to.")
	}
	row, err := s.queries.WithTx(tx).SendTicket(ctx, params)
	if isUnique(err, "ticket_transfers_open_idx") {
		return "", apierr.Conflict("ALREADY_OFFERED", "This ticket is already on offer to someone. Cancel that first.")
	}
	if err != nil {
		return "", err
	}
	switch {
	case !row.TicketOk:
		return "", apierr.Conflict("TICKET_NOT_SENDABLE", "Only an unused ticket for a date still to come, not up for resale, can be sent.")
	case !row.RecipientOk:
		return "", apierr.New(404, "USER_NOT_FOUND", "We couldn't find that person.")
	}
	if row.InviteEmail != "" {
		// No account yet: tell them by email. Signing up with this address
		// is what lets them accept, so the link only opens the app.
		if s.emails == nil {
			return row.TransferID, nil
		}
		message := mail.TicketOffered(row.InviteEmail, row.SenderName, row.EventName, localTime(row.StartsAt, row.Timezone))
		if err := s.emails.EnqueueEmail(ctx, tx, message); err != nil {
			return "", err
		}
		return row.TransferID, nil
	}
	if err := s.notify(ctx, tx, notify.Notification{
		UserID: row.RecipientID, ActorID: sender.UserID, EventID: row.EventID, Kind: notify.KindTicketReceived,
		Title: row.EventName, Body: row.SenderName + " sent you a ticket. Accept it to make it yours.",
		Data: map[string]string{"transferId": row.TransferID},
	}); err != nil {
		return "", err
	}
	return row.TransferID, nil
}

// Accept takes an offered ticket. It gets a new code and barcode, so the
// sender's copy stops working at the door.
func (s *Service) Accept(ctx context.Context, recipient auth.Principal, transferID string) (string, error) {
	codes, err := ticketCodes(1)
	if err != nil {
		return "", err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	ticketID, err := s.queries.WithTx(tx).AcceptTransfer(ctx, ticketsdb.AcceptTransferParams{TransferID: transferID, UserID: recipient.UserID, NewCode: codes[0]})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errTransferNotFound
	}
	if err != nil {
		return "", err
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: recipient.UserID, Action: "ticket.transferred", SubjectType: "ticket", SubjectID: ticketID,
		Metadata: map[string]any{"transferId": transferID}}); err != nil {
		return "", err
	}
	return ticketID, tx.Commit(ctx)
}

// Respond declines an offer (as the recipient) or withdraws it (as the sender).
func (s *Service) Respond(ctx context.Context, user auth.Principal, transferID, status string) error {
	changed, err := s.queries.RespondToTransfer(ctx, ticketsdb.RespondToTransferParams{TransferID: transferID, UserID: user.UserID, Status: status})
	if err != nil {
		return err
	}
	if changed == 0 {
		return errTransferNotFound
	}
	return nil
}

type Transfer struct {
	ID         string  `json:"id"`
	TicketID   string  `json:"ticketId"`
	Incoming   bool    `json:"incoming"`
	FromName   string  `json:"fromName"`
	FromHandle *string `json:"fromHandle"`
	FromAvatar string  `json:"fromAvatarUrl"`
	ToName     string  `json:"toName"`
	ToHandle   *string `json:"toHandle"`
	// Set when it was sent to an email address with no account yet.
	ToEmail   string    `json:"toEmail"`
	EventID   string    `json:"eventId"`
	EventName string    `json:"eventName"`
	ImageURL  string    `json:"imageUrl"`
	DateID    string    `json:"dateId"`
	StartsAt  time.Time `json:"startsAt"`
	TierName  string    `json:"tierName"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (s *Service) Transfers(ctx context.Context, user auth.Principal) ([]Transfer, error) {
	rows, err := s.queries.Transfers(ctx, user.UserID)
	if err != nil {
		return nil, err
	}
	out := make([]Transfer, 0, len(rows))
	for _, r := range rows {
		out = append(out, Transfer{ID: r.ID, TicketID: r.TicketID, Incoming: r.Incoming, FromName: r.FromName, FromHandle: r.FromHandle,
			FromAvatar: r.FromAvatar, ToName: r.ToName, ToHandle: r.ToHandle, ToEmail: r.ToEmail, EventID: r.EventID, EventName: r.EventName, ImageURL: r.ImageUrl,
			DateID: r.DateID, StartsAt: r.StartsAt, TierName: r.TierName, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt})
	}
	return out, nil
}

// ---- cancelling ----

type Cancellation struct {
	Dates      int32 `json:"dates"`
	Tickets    int32 `json:"tickets"`
	Refunds    int32 `json:"refunds"`
	RefundKobo int64 `json:"refundKobo"`
	// CostKobo is what Paystack keeps from the refunded payments. It comes
	// out of the organizer's wallet as the refunds go out.
	CostKobo int64 `json:"costKobo"`
}

// CancelEvent calls off a whole event (dateID "") or one date of it. Tickets
// stop working, checkouts in progress are let go, every paid order is
// queued for a full refund, and ticket holders are emailed.
func (s *Service) CancelEvent(ctx context.Context, organizer auth.Principal, eventID, dateID, reason string) (Cancellation, error) {
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > 300 || strings.ContainsRune(reason, 0) {
		return Cancellation{}, invalid("reason", "Keep the reason to 300 characters.")
	}
	owner, err := s.owner(ctx, organizer, eventID)
	if err != nil {
		return Cancellation{}, err
	}
	if owner.Status == "cancelled" {
		return Cancellation{}, apierr.Conflict("EVENT_CANCELLED", "This event is already cancelled.")
	}
	message := "It's been called off. If you paid, your money is on its way back to the card or account you paid with; banks usually take a few days."
	if dateID != "" {
		message = "This date has been called off. If you paid, your money is on its way back to the card or account you paid with; banks usually take a few days."
	}
	if reason != "" {
		message = "The organizer said: " + reason + "\n\n" + message
	}
	var date *string
	if dateID != "" {
		date = &dateID
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Cancellation{}, err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).CancelDates(ctx, ticketsdb.CancelDatesParams{
		EventID: eventID, DateID: date, Reason: reason, Message: message, AuthorID: organizer.UserID,
	})
	if err != nil {
		return Cancellation{}, err
	}
	if row.Dates == 0 {
		return Cancellation{}, apierr.New(404, "DATE_NOT_FOUND", "There's no date still on to call off.")
	}
	if _, err := tx.Exec(ctx, `UPDATE events e SET series_ends_at = COALESCE(
		(SELECT max(d.ends_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled'), e.series_ends_at)
		WHERE e.id = $1`, eventID); err != nil {
		return Cancellation{}, err
	}
	action := "event.cancelled"
	if date != nil {
		action = "event.date_cancelled"
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: organizer.UserID, Action: action, SubjectType: "event", SubjectID: eventID,
		Metadata: map[string]any{"dateId": dateID, "tickets": row.Tickets, "refunds": row.Refunds, "refundKobo": row.RefundKobo, "costKobo": row.CostKobo}}); err != nil {
		return Cancellation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Cancellation{}, err
	}
	return Cancellation{Dates: row.Dates, Tickets: row.Tickets, Refunds: row.Refunds, RefundKobo: row.RefundKobo, CostKobo: row.CostKobo}, nil
}

// CancellationPreview is what calling off would mean, shown before the
// organizer confirms: tickets that stop working, money refunded, and what
// Paystack keeps from those refunds, which comes out of their wallet.
type CancellationPreview struct {
	Tickets    int32 `json:"tickets"`
	Refunds    int32 `json:"refunds"`
	RefundKobo int64 `json:"refundKobo"`
	CostKobo   int64 `json:"costKobo"`
}

func (s *Service) PreviewCancellation(ctx context.Context, organizer auth.Principal, eventID, dateID string) (CancellationPreview, error) {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return CancellationPreview{}, err
	}
	var date *string
	if dateID != "" {
		date = &dateID
	}
	row, err := s.queries.CancellationPreview(ctx, ticketsdb.CancellationPreviewParams{EventID: eventID, DateID: date})
	if err != nil {
		return CancellationPreview{}, err
	}
	return CancellationPreview{Tickets: row.Tickets, Refunds: row.Orders, RefundKobo: row.RefundKobo, CostKobo: row.CostKobo}, nil
}

// SendRefunds sends queued refunds to Paystack, retrying with growing gaps
// when Paystack is down or says no; after 8 tries a refund waits for a
// person. The worker runs it every minute.
func (s *Service) SendRefunds(ctx context.Context) (int, error) {
	if err := s.queries.QueueRefundsDue(ctx); err != nil {
		return 0, err
	}
	claimed, err := s.queries.ClaimRefunds(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, r := range claimed {
		if r.PaymentReference == nil {
			if err := s.queries.RefundFailed(ctx, ticketsdb.RefundFailedParams{RefundID: r.ID, Error: "order has no payment reference"}); err != nil {
				return sent, err
			}
			continue
		}
		err := s.paystack.Refund(ctx, paystack.RefundRequest{Transaction: *r.PaymentReference, AmountKobo: r.AmountKobo, Currency: r.Currency})
		if err != nil {
			slog.ErrorContext(ctx, "refund not accepted by Paystack", "refund", r.ID, "attempt", r.Attempts, "error", err)
			if err := s.queries.RefundFailed(ctx, ticketsdb.RefundFailedParams{RefundID: r.ID, Error: err.Error()}); err != nil {
				return sent, err
			}
			continue
		}
		if err := s.recordRefund(ctx, r.ID, r.OrderID, r.AmountKobo); err != nil {
			// Paystack has the money going back but the wallet doesn't show it
			// yet. A retry would be refused as already refunded, so this needs
			// reconciling by hand.
			slog.ErrorContext(ctx, "refund accepted by Paystack but not recorded; reconcile by hand",
				"refund", r.ID, "order", r.OrderID, "amount_kobo", r.AmountKobo, "error", err)
			return sent, err
		}
		sent++
	}
	return sent, nil
}

// recordRefund marks a refund as accepted by Paystack and writes the money
// back out of the wallet, together.
func (s *Service) recordRefund(ctx context.Context, refundID, orderID string, amountKobo int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if err := queries.RefundSubmitted(ctx, refundID); err != nil {
		return err
	}
	if err := queries.RefundOrderMoney(ctx, orderID); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: "order.refunded", SubjectType: "order", SubjectID: orderID,
		Metadata: map[string]any{"amountKobo": amountKobo}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- messages to ticket holders ----

// Announce sends the organizer's own message to everyone holding tickets
// (for one date, or every date still to come).
func (s *Service) Announce(ctx context.Context, organizer auth.Principal, eventID, dateID, message string) error {
	message = strings.TrimSpace(message)
	if message == "" || utf8.RuneCountInString(message) > 2000 || strings.ContainsRune(message, 0) {
		return invalid("message", "Write 1 to 2,000 characters.")
	}
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return err
	}
	var date *string
	if dateID != "" {
		date = &dateID
	}
	_, err := s.queries.AddAnnouncement(ctx, ticketsdb.AddAnnouncementParams{EventID: eventID, DateID: date, Message: message, AuthorID: organizer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return apierr.New(404, "DATE_NOT_FOUND", "That date isn't part of this event.")
	}
	return err
}

// SendEventUpdates emails changes and announcements to ticket holders.
// Messages for the same event and dates that came in together go as one
// email. The worker runs it every minute.
func (s *Service) SendEventUpdates(ctx context.Context) (int, error) {
	if s.emails == nil {
		return 0, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	updates, err := queries.ClaimEventUpdates(ctx)
	if err != nil {
		return 0, err
	}
	type group struct {
		eventID, eventName string
		dateID             *string
		cancelled          bool
		parts              []string
	}
	groups := map[string]*group{}
	var order []string
	for _, u := range updates {
		key := u.EventID + "|"
		if u.DateID != nil {
			key += *u.DateID
		}
		g, ok := groups[key]
		if !ok {
			g = &group{eventID: u.EventID, eventName: u.EventName, dateID: u.DateID}
			groups[key] = g
			order = append(order, key)
		}
		g.cancelled = g.cancelled || u.Kind == "cancelled"
		g.parts = append(g.parts, u.Message)
	}
	sent := 0
	for _, key := range order {
		g := groups[key]
		recipients, err := queries.UpdateRecipients(ctx, ticketsdb.UpdateRecipientsParams{EventID: g.eventID, DateID: g.dateID, Cancelled: g.cancelled})
		if err != nil {
			return 0, err
		}
		heading := "Update"
		if g.cancelled {
			heading = "Cancelled"
		}
		body := strings.Join(g.parts, "\n\n")
		messages := make([]mail.Message, 0, len(recipients))
		notifications := make([]notify.Notification, 0, len(recipients))
		data := map[string]string{}
		if g.dateID != nil {
			data["dateId"] = *g.dateID
		}
		for _, r := range recipients {
			messages = append(messages, mail.EventUpdate(r.Email, g.eventName, heading, body))
			notifications = append(notifications, notify.Notification{
				UserID: r.UserID, EventID: g.eventID, Kind: notify.KindEventUpdate,
				Title: heading + ": " + g.eventName, Body: body, Data: data,
			})
		}
		if err := s.emails.EnqueueEmails(ctx, tx, messages); err != nil {
			return 0, err
		}
		if err := s.notify(ctx, tx, notifications...); err != nil {
			return 0, err
		}
		sent += len(messages)
	}
	return sent, tx.Commit(ctx)
}
