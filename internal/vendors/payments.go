package vendors

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/vendors/vendorsdb"
)

const (
	// ReferencePrefix marks a stall payment's Paystack reference, so the
	// payment webhook can hand it here.
	ReferencePrefix = "VRS-"
	// How long a stall is held while the vendor is on Paystack.
	holdFor = 30 * time.Minute
)

type PayInput struct {
	ReturnURL string          `json:"returnUrl"`
	PayWith   payments.Choice `json:"payWith"`
}

// Pay starts paying a stall fee: a stall of the type is held for the
// vendor while they pay. Asking again while a payment is in progress
// returns the same one.
func (s *Service) Pay(ctx context.Context, owner auth.Principal, stallID string, in PayInput) (Stall, error) {
	row, role, err := s.stallFor(ctx, owner, stallID)
	if err != nil {
		return Stall{}, err
	}
	if role != "vendor" {
		return Stall{}, errStallNotFound
	}
	if !slices.Contains(actions(row, role, s.now()), "pay") {
		if row.Status == "awaiting_payment" && !s.now().Before(row.PayBy) {
			return Stall{}, errPayByPassed
		}
		return Stall{}, errWrongStage
	}
	if latest, err := s.queries.LatestStallPayment(ctx, stallID); err == nil && latest.Status == "pending" && latest.ExpiresAt.After(s.now()) {
		// Carrying on with the one in progress, unless they picked another way
		// to pay. One without a page is a charge Paystack hasn't answered for.
		if !in.PayWith.Given() || latest.AuthorizationUrl == nil {
			return s.present(ctx, row, role)
		}
		if err := s.paystack.Check(ctx, owner.UserID, in.PayWith); err != nil {
			return Stall{}, err
		}
		checked, err := s.Verify(ctx, owner, stallID)
		if err != nil || checked.Status != "awaiting_payment" {
			return checked, err // it had gone through after all
		}
		if err := s.dropPayment(ctx, stallID); err != nil {
			return Stall{}, err
		}
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Stall{}, err
	}
	if !s.paystack.Configured() {
		return Stall{}, errNoPayments
	}
	callback, err := s.returnURL(in.ReturnURL)
	if err != nil {
		return Stall{}, err
	}
	if err := s.paystack.Check(ctx, owner.UserID, in.PayWith); err != nil {
		return Stall{}, err
	}
	email, err := s.ownerEmail(ctx, owner.UserID)
	if err != nil {
		return Stall{}, err
	}
	reference, err := newReference()
	if err != nil {
		return Stall{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Stall{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	locked, err := queries.LockStall(ctx, stallID)
	if err != nil {
		return Stall{}, err
	}
	if locked.Status != "awaiting_payment" {
		return Stall{}, errWrongStage
	}
	if err := takeOne(ctx, queries, locked.StallTypeID); err != nil {
		return Stall{}, err
	}
	payment, err := queries.CreateStallPayment(ctx, vendorsdb.CreateStallPaymentParams{
		StallID: stallID, EventID: row.EventID, OrganizerID: row.OrganizerID, VendorOwnerID: owner.UserID,
		FeeKobo: row.FeeKobo, VeraFeeKobo: VeraFee(row.FeeKobo), PaymentReference: reference, ExpiresAt: s.now().Add(holdFor),
	})
	if err != nil {
		return Stall{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Stall{}, err
	}

	started, err := s.paystack.Start(ctx, payments.Request{UserID: owner.UserID, Choice: in.PayWith, InitializeRequest: paystack.InitializeRequest{
		Email: email, AmountKobo: payment.AmountKobo, Currency: payment.Currency, Reference: reference, CallbackURL: callback,
		Metadata: map[string]any{"stallPaymentId": payment.ID, "stallId": stallID, "eventId": row.EventID},
	}})
	if err != nil {
		s.releaseUnpaid(ctx, payment.ID, locked.StallTypeID)
		return Stall{}, err
	}
	if started.Settled != nil {
		if err := s.Confirm(ctx, *started.Settled); err != nil {
			// The money has moved; the webhook or a check finishes it.
			slog.ErrorContext(ctx, "confirming a stall payment by saved card", "payment", payment.ID, "error", err)
		}
		return s.Get(ctx, owner, stallID)
	}
	if err := s.queries.SetStallPaymentURL(ctx, vendorsdb.SetStallPaymentURLParams{ID: payment.ID, AuthorizationUrl: started.AuthorizationURL}); err != nil {
		return Stall{}, err
	}
	return s.Get(ctx, owner, stallID)
}

// dropPayment gives up a stall payment in progress, to pay another way. If
// it's paid after all, it's treated like any late payment.
func (s *Service) dropPayment(ctx context.Context, stallID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if _, err := queries.LockStall(ctx, stallID); err != nil {
		return err
	}
	if err := s.dropHold(ctx, queries, stallID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) ownerEmail(ctx context.Context, userID string) (string, error) {
	var email string
	err := s.pool.QueryRow(ctx, "SELECT email FROM users WHERE id = $1", userID).Scan(&email)
	return email, err
}

// releaseUnpaid cancels a payment that never started and frees its stall.
func (s *Service) releaseUnpaid(ctx context.Context, paymentID, stallTypeID string) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "releasing a stall hold", "payment", paymentID, "error", err)
		return
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if _, err := queries.CancelStallPayment(ctx, paymentID); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.ErrorContext(ctx, "releasing a stall hold", "payment", paymentID, "error", err)
		}
		return
	}
	if err := queries.ReleaseStall(ctx, stallTypeID); err != nil {
		slog.ErrorContext(ctx, "releasing a stall hold", "payment", paymentID, "error", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		slog.ErrorContext(ctx, "releasing a stall hold", "payment", paymentID, "error", err)
	}
}

func (s *Service) returnURL(requested string) (string, error) {
	if len(s.returnURLs) == 0 {
		return "", errNoPayments
	}
	if requested == "" {
		return s.returnURLs[0], nil
	}
	if !slices.Contains(s.returnURLs, requested) {
		return "", invalid("returnUrl", "That return address isn't allowed.")
	}
	return requested, nil
}

func newReference() (string, error) {
	random, err := randomCode(16)
	return ReferencePrefix + random, err
}

// randomCode is n Crockford characters, easy to read out.
func randomCode(n int) (string, error) {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, c := range raw {
		b.WriteByte(alphabet[int(c)%len(alphabet)])
	}
	return b.String(), nil
}

// Verify asks Paystack about the stall's latest payment and settles it.
func (s *Service) Verify(ctx context.Context, caller auth.Principal, stallID string) (Stall, error) {
	row, role, err := s.stallFor(ctx, caller, stallID)
	if err != nil {
		return Stall{}, err
	}
	payment, err := s.queries.LatestStallPayment(ctx, stallID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Stall{}, errPaymentNotFound
	}
	if err != nil {
		return Stall{}, err
	}
	if payment.Status == "pending" || payment.Status == "expired" || payment.Status == "cancelled" {
		txn, err := s.paystack.Verify(ctx, payment.PaymentReference)
		if err != nil {
			slog.ErrorContext(ctx, "verifying a stall payment", "payment", payment.ID, "error", err)
			return Stall{}, apierr.New(502, "PAYMENT_CHECK_FAILED", "We couldn't check the payment just now. Try again in a moment.")
		}
		if err := s.Confirm(ctx, txn); err != nil {
			return Stall{}, err
		}
		if row, err = s.queries.GetStall(ctx, stallID); err != nil {
			return Stall{}, err
		}
	}
	return s.present(ctx, row, role)
}

// Confirm settles a stall payment from what Paystack reported (verify or
// the webhook). Paid in full: the stall is confirmed. A payment that comes
// after its hold ran out keeps the stall if one is still free and the
// vendor is still due to pay; otherwise it goes back (Vera covers
// Paystack's fee, as the late arrival wasn't anyone's choice).
func (s *Service) Confirm(ctx context.Context, txn paystack.Transaction) error {
	if txn.Status != "success" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	payment, err := queries.LockStallPaymentByReference(ctx, txn.Reference)
	if errors.Is(err, pgx.ErrNoRows) {
		slog.WarnContext(ctx, "a stall payment for an unknown reference", "reference", txn.Reference)
		return nil
	}
	if err != nil {
		return err
	}
	if payment.Status != "pending" && payment.Status != "expired" && payment.Status != "cancelled" {
		return nil // already settled
	}
	stall, err := queries.LockStall(ctx, payment.StallID)
	if err != nil {
		return err
	}
	fee := txn.ProcessorFee()
	paid := txn.AmountKobo == payment.AmountKobo && strings.EqualFold(txn.Currency, payment.Currency) && stall.Status == "awaiting_payment"
	if paid && payment.Status != "pending" {
		// The hold ran out: take a stall again if one is still free.
		savepoint, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		if takeErr := takeOne(ctx, s.queries.WithTx(savepoint), stall.StallTypeID); takeErr != nil {
			if err := savepoint.Rollback(ctx); err != nil {
				return err
			}
			paid = false
		} else if err := savepoint.Commit(ctx); err != nil {
			return err
		}
	}
	if !paid {
		if payment.Status == "pending" {
			if err := queries.ReleaseStall(ctx, stall.StallTypeID); err != nil {
				return err
			}
		}
		slog.WarnContext(ctx, "a stall payment can't be used and will be refunded", "payment", payment.ID, "amountKobo", txn.AmountKobo)
		if err := queries.MarkStallPaymentRefundDue(ctx, vendorsdb.MarkStallPaymentRefundDueParams{PaymentID: payment.ID, Cause: "late", ProcessorFeeKobo: fee}); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	paidAt := txn.PaidAt
	if paidAt.IsZero() {
		paidAt = s.now()
	}
	if err := queries.MarkStallPaid(ctx, vendorsdb.MarkStallPaidParams{PaymentID: payment.ID, PaidAt: paidAt, ProcessorFeeKobo: fee}); err != nil {
		return err
	}
	if _, err := queries.MoveStall(ctx, vendorsdb.MoveStallParams{ID: stall.ID, Status: "confirmed", FromStatuses: []string{"awaiting_payment"}}); err != nil {
		return err
	}
	row, err := queries.GetStall(ctx, stall.ID)
	if err != nil {
		return err
	}
	if _, err := s.notifier.Send(ctx, tx, notify.Notification{
		UserID: row.OrganizerID, ActorID: row.VendorOwnerID, Kind: notify.KindStallUpdate, EventID: row.EventID,
		Title: row.VendorName + " paid for their stall", Body: "Their " + row.StallTypeName + " stall at " + row.EventName + " is confirmed.",
		Data: map[string]string{"stallId": row.ID, "eventId": row.EventID},
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- Background jobs ----

// ExpireHolds gives back stalls held by payments nobody finished in time.
func (s *Service) ExpireHolds(ctx context.Context) (int, error) {
	expired, err := s.queries.ExpireStallPayments(ctx)
	if err != nil {
		return 0, err
	}
	for _, p := range expired {
		if err := s.queries.ReleaseStall(ctx, p.StallTypeID); err != nil {
			return 0, err
		}
	}
	return len(expired), nil
}

// ExpireStalls closes invitations, requests and acceptances nobody acted
// on by the pay-by date, and tells both sides.
func (s *Service) ExpireStalls(ctx context.Context) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	expired, err := s.queries.WithTx(tx).ExpireStalls(ctx)
	if err != nil || len(expired) == 0 {
		return 0, err
	}
	notices := make([]notify.Notification, 0, 2*len(expired))
	for _, row := range expired {
		vendorBody, hostTitle := "The date to accept passed, so the invitation closed.", row.VendorName+" didn't answer in time"
		switch {
		case row.RespondedAt != nil:
			vendorBody, hostTitle = "The stall fee wasn't paid in time, so the stall went back.", row.VendorName+" didn't pay in time"
		case row.Origin == "request":
			vendorBody, hostTitle = "The organiser didn't answer your request in time.", "A request from "+row.VendorName+" closed"
		}
		data := map[string]string{"stallId": row.ID, "eventId": row.EventID}
		notices = append(notices,
			notify.Notification{UserID: row.VendorOwnerID, Kind: notify.KindStallUpdate, EventID: row.EventID,
				Title: "Your stall at " + row.EventName + " closed", Body: vendorBody, Data: data, DedupeKey: "stall-expired:" + row.ID},
			notify.Notification{UserID: row.OrganizerID, Kind: notify.KindStallUpdate, EventID: row.EventID,
				Title: hostTitle, Body: "Their " + row.StallTypeName + " stall at " + row.EventName + " is free again.", Data: data, DedupeKey: "stall-expired:" + row.ID})
	}
	if _, err := s.notifier.Send(ctx, tx, notices...); err != nil {
		return 0, err
	}
	return len(expired), tx.Commit(ctx)
}

// SendPayByReminders tells vendors with an invitation to answer or a stall
// to pay for that the date is close: three days before, and again the day
// before. Each goes once, in the app and by email.
func (s *Service) SendPayByReminders(ctx context.Context) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	due, err := s.queries.WithTx(tx).StallRemindersDue(ctx)
	if err != nil || len(due) == 0 {
		return 0, err
	}
	sent := 0
	for _, row := range due {
		day := lagosDay(row.PayBy)
		title, body := "Answer "+row.EventName+" by "+day, "Your invitation to a "+row.StallTypeName+" stall closes after that."
		if row.Status == "awaiting_payment" {
			title, body = "Pay for your stall by "+day, naira(row.FeeKobo+VeraFee(row.FeeKobo))+" keeps your "+row.StallTypeName+" stall at "+row.EventName+"."
		}
		stored, err := s.notifier.Send(ctx, tx, notify.Notification{
			UserID: row.VendorOwnerID, Kind: notify.KindStallUpdate, EventID: row.EventID, Title: title, Body: body,
			Data: map[string]string{"stallId": row.ID, "eventId": row.EventID}, DedupeKey: row.ReminderKey,
		})
		if err != nil {
			return 0, err
		}
		if stored == 0 {
			continue // the vendor's account has gone
		}
		if err := s.emails.EnqueueEmail(ctx, tx, mail.StallReminder(row.VendorEmail, title, body)); err != nil {
			return 0, err
		}
		sent++
	}
	return sent, tx.Commit(ctx)
}

// SendRefunds sends stall fees back through Paystack.
func (s *Service) SendRefunds(ctx context.Context) (int, error) {
	due, err := s.queries.StallRefundsDue(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, r := range due {
		if r.RefundKobo > 0 {
			if err := s.paystack.Refund(ctx, paystack.RefundRequest{Transaction: r.PaymentReference, AmountKobo: r.RefundKobo, Currency: r.Currency}); err != nil {
				slog.ErrorContext(ctx, "stall refund not accepted by Paystack", "payment", r.ID, "error", err)
				continue
			}
		}
		if err := s.queries.StallPaymentRefunded(ctx, r.ID); err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}

// SettleFees makes stall fees withdrawable once the event has been over
// for the settling delay, like ticket money.
func (s *Service) SettleFees(delay time.Duration) func(context.Context) (int, error) {
	return func(ctx context.Context) (int, error) {
		settled, err := s.queries.SettleStallFees(ctx, delay)
		if err != nil {
			return 0, err
		}
		if settled.Payments > 0 {
			slog.InfoContext(ctx, "settled stall fees", "payments", settled.Payments, "amountKobo", settled.AmountKobo)
		}
		return int(settled.Payments), nil
	}
}

// CloseCalledOffEvents ends stalls at events that have been called off:
// paid fees go back in full (the organiser covers Paystack's fee), holds
// are dropped, and the vendor is told.
func (s *Service) CloseCalledOffEvents(ctx context.Context) (int, error) {
	ids, err := s.queries.StallsOfCalledOffEvents(ctx)
	if err != nil {
		return 0, err
	}
	closed := 0
	for _, id := range ids {
		if err := s.closeForCalledOff(ctx, id); err != nil {
			return closed, err
		}
		closed++
	}
	return closed, nil
}

func (s *Service) closeForCalledOff(ctx context.Context, stallID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if _, err := queries.LockStall(ctx, stallID); err != nil {
		return err
	}
	row, err := queries.GetStall(ctx, stallID)
	if err != nil {
		return err
	}
	switch row.Status {
	case "confirmed":
		if err := s.refundConfirmed(ctx, queries, row, "organizer"); err != nil {
			return err
		}
	case "awaiting_payment":
		if err := s.dropHold(ctx, queries, stallID); err != nil {
			return err
		}
	}
	if _, err := queries.MoveStall(ctx, vendorsdb.MoveStallParams{ID: stallID, Status: "cancelled",
		FromStatuses: []string{"invited", "requested", "awaiting_payment", "confirmed"}, ClosedReason: "The event was called off."}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	body := "Nothing more to do."
	if row.Status == "confirmed" {
		body = "Your stall fee is on its way back to you."
	}
	if _, err := s.notifier.Send(ctx, tx, notify.Notification{
		UserID: row.VendorOwnerID, ActorID: row.OrganizerID, Kind: notify.KindStallUpdate, EventID: row.EventID,
		Title: row.EventName + " has been called off", Body: body, Data: map[string]string{"stallId": row.ID, "eventId": row.EventID},
		DedupeKey: "stall-called-off:" + row.ID,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
