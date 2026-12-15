// Package featured sells days on Home: an organizer pays to have an event
// featured, a fixed number of events a day (Lagos days), paid through
// Paystack like tickets. The money is Vera's revenue.
package featured

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/featured/featureddb"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
)

const (
	// PricePerDayKobo is what one day on Home costs (₦2,000).
	PricePerDayKobo int64 = 200_000
	// PlacesPerDay is how many events can be featured on one day. The
	// database enforces it too (featured_days' check).
	PlacesPerDay = 10
	MaxDays      = 30
	holdFor      = 30 * time.Minute
	// ReferencePrefix marks a featured booking's Paystack reference, so the
	// shared webhook knows where to send it.
	ReferencePrefix = "VRF-"
)

var (
	errEventNotFound   = apierr.NotFound("We couldn't find that event.")
	errNotHost         = apierr.Forbidden("Only the event's organizer can do that.")
	errBookingNotFound = apierr.NotFound("We couldn't find that booking.")
	errNoPayments      = apierr.New(503, "PAYMENTS_UNAVAILABLE", "Paying isn't available right now.")
	lagos              = func() *time.Location {
		location, err := time.LoadLocation("Africa/Lagos")
		if err != nil {
			return time.FixedZone("WAT", 3600)
		}
		return location
	}()
)

type Service struct {
	pool       *pgxpool.Pool
	queries    *featureddb.Queries
	paystack   *payments.Gateway
	returnURLs []string
	now        func() time.Time
}

func NewService(pool *pgxpool.Pool, client *payments.Gateway, returnURLs []string) *Service {
	return &Service{pool: pool, queries: featureddb.New(pool), paystack: client, returnURLs: returnURLs, now: time.Now}
}

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

func today(now time.Time) time.Time {
	local := now.In(lagos)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
}

type Day struct {
	Day  string `json:"day"`
	Left int32  `json:"placesLeft"`
}

type Availability struct {
	PricePerDayKobo int64 `json:"pricePerDayKobo"`
	Days            []Day `json:"days"`
}

// Availability is how many places are left on each day from a date.
func (s *Service) Availability(ctx context.Context, from string, days int) (Availability, error) {
	first := today(s.now())
	if from != "" {
		parsed, err := time.Parse(time.DateOnly, from)
		if err != nil {
			return Availability{}, invalid("from", "Use a date like 2027-01-31.")
		}
		first = parsed
	}
	days = min(max(days, 1), 60)
	rows, err := s.queries.Availability(ctx, featureddb.AvailabilityParams{PerDay: PlacesPerDay, FirstDay: first, Days: int32(days)}) // #nosec G115 -- 1..60
	if err != nil {
		return Availability{}, err
	}
	out := Availability{PricePerDayKobo: PricePerDayKobo, Days: make([]Day, 0, len(rows))}
	for _, row := range rows {
		out.Days = append(out.Days, Day{Day: row.Day.Format(time.DateOnly), Left: max(row.PlacesLeft, 0)})
	}
	return out, nil
}

type Booking struct {
	ID               string     `json:"id"`
	EventID          string     `json:"eventId"`
	FirstDay         string     `json:"firstDay"`
	Days             int32      `json:"days"`
	AmountKobo       int64      `json:"amountKobo"`
	Currency         string     `json:"currency"`
	Status           string     `json:"status"`
	Reference        string     `json:"reference"`
	AuthorizationURL *string    `json:"authorizationUrl"`
	HoldExpiresAt    time.Time  `json:"holdExpiresAt"`
	PaidAt           *time.Time `json:"paidAt"`
	CreatedAt        time.Time  `json:"createdAt"`
}

func present(b featureddb.FeaturedBooking) Booking {
	return Booking{
		ID: b.ID, EventID: b.EventID, FirstDay: b.FirstDay.Format(time.DateOnly), Days: b.Days, AmountKobo: b.AmountKobo,
		Currency: b.Currency, Status: b.Status, Reference: b.PaymentReference, AuthorizationURL: b.AuthorizationUrl,
		HoldExpiresAt: b.ExpiresAt, PaidAt: b.PaidAt, CreatedAt: b.CreatedAt,
	}
}

type BookInput struct {
	FirstDay  string          `json:"firstDay"`
	Days      int             `json:"days"`
	ReturnURL string          `json:"returnUrl"`
	PayWith   payments.Choice `json:"payWith"`
}

func (s *Service) event(ctx context.Context, organizer auth.Principal, eventID string) (featureddb.FeaturedEventRow, error) {
	event, err := s.queries.FeaturedEvent(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return event, errEventNotFound
	}
	if err != nil {
		return event, err
	}
	if event.OrganizerID != organizer.UserID {
		if event.Status == "draft" {
			return event, errEventNotFound
		}
		return event, errNotHost
	}
	return event, nil
}

// Book holds places for an event on a run of days and starts the payment.
// Places are taken in the same transaction as the booking, so two
// organizers can never both get a day's last place.
func (s *Service) Book(ctx context.Context, organizer auth.Principal, eventID string, in BookInput) (Booking, error) {
	event, err := s.event(ctx, organizer, eventID)
	if err != nil {
		return Booking{}, err
	}
	if event.Status != "published" {
		return Booking{}, apierr.Conflict("EVENT_NOT_LIVE", "Publish the event before featuring it.")
	}
	first, err := time.Parse(time.DateOnly, in.FirstDay)
	if err != nil {
		return Booking{}, invalid("firstDay", "Use a date like 2027-01-31.")
	}
	if in.Days < 1 || in.Days > MaxDays {
		return Booking{}, invalid("days", fmt.Sprintf("Book 1 to %d days at a time.", MaxDays))
	}
	if first.Before(today(s.now())) {
		return Booking{}, invalid("firstDay", "Pick today or a day after.")
	}
	last := first.AddDate(0, 0, in.Days-1)
	if last.After(today(event.LastEndsAt)) {
		return Booking{}, invalid("days", "Feature the event only on days before it's over.")
	}
	if !s.paystack.Configured() {
		return Booking{}, errNoPayments
	}
	callback, err := s.returnURL(in.ReturnURL)
	if err != nil {
		return Booking{}, err
	}
	if err := s.paystack.Check(ctx, organizer.UserID, in.PayWith); err != nil {
		return Booking{}, err
	}
	reference, err := newReference()
	if err != nil {
		return Booking{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Booking{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	booking, err := queries.CreateBooking(ctx, featureddb.CreateBookingParams{
		EventID: eventID, OrganizerID: organizer.UserID, FirstDay: first, Days: int32(in.Days), // #nosec G115 -- 1..30
		AmountKobo: PricePerDayKobo * int64(in.Days), PaymentReference: reference, ExpiresAt: s.now().Add(holdFor),
	})
	if err != nil {
		return Booking{}, err
	}
	if _, err := queries.TakeDays(ctx, booking.ID); err != nil {
		return Booking{}, explainTaken(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Booking{}, err
	}

	started, err := s.paystack.Start(ctx, payments.Request{UserID: organizer.UserID, Choice: in.PayWith, InitializeRequest: paystack.InitializeRequest{
		Email: event.OrganizerEmail, AmountKobo: booking.AmountKobo, Currency: booking.Currency, Reference: reference,
		CallbackURL: callback, Metadata: map[string]any{"featuredBookingId": booking.ID, "eventId": eventID},
	}})
	if err != nil {
		s.cancel(ctx, booking.ID)
		return Booking{}, err
	}
	if started.Settled != nil {
		if status, err := s.confirm(ctx, *started.Settled); err != nil {
			// The money has moved; the webhook or a check finishes it.
			slog.ErrorContext(ctx, "confirming a featured payment by saved card", "booking", booking.ID, "error", err)
		} else if status != "" {
			booking.Status = status
		}
		return present(booking), nil
	}
	if err := s.queries.SetBookingPayment(ctx, featureddb.SetBookingPaymentParams{ID: booking.ID, AuthorizationUrl: started.AuthorizationURL}); err != nil {
		return Booking{}, err
	}
	booking.AuthorizationUrl = started.AuthorizationURL
	return present(booking), nil
}

// explainTaken turns a refused place into something the organizer can act on.
func explainTaken(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23514": // featured_days' check: the day is full
			return apierr.Conflict("FEATURED_FULL", "One of those days is fully booked. Check which days have places.")
		case "23505": // featured_slots' key: the event already has the day
			return apierr.Conflict("ALREADY_FEATURED", "The event is already featured on one of those days.")
		}
	}
	return err
}

// cancel drops a booking that never got paid for and gives its places back.
func (s *Service) cancel(ctx context.Context, bookingID string) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "releasing featured places", "booking", bookingID, "error", err)
		return
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if _, err := queries.CancelBooking(ctx, bookingID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		slog.ErrorContext(ctx, "releasing featured places", "booking", bookingID, "error", err)
		return
	}
	if err := queries.ReleaseDays(ctx, bookingID); err != nil {
		slog.ErrorContext(ctx, "releasing featured places", "booking", bookingID, "error", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		slog.ErrorContext(ctx, "releasing featured places", "booking", bookingID, "error", err)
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
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(ReferencePrefix)
	for _, c := range raw {
		b.WriteByte(alphabet[int(c)%len(alphabet)])
	}
	return b.String(), nil
}

// Bookings lists an event's featured bookings, for its organizer.
func (s *Service) Bookings(ctx context.Context, organizer auth.Principal, eventID string) ([]Booking, error) {
	if _, err := s.event(ctx, organizer, eventID); err != nil {
		return nil, err
	}
	rows, err := s.queries.EventBookings(ctx, eventID)
	if err != nil {
		return nil, err
	}
	out := make([]Booking, 0, len(rows))
	for _, row := range rows {
		out = append(out, present(row))
	}
	return out, nil
}

// Verify asks Paystack about a booking's payment and settles it.
func (s *Service) Verify(ctx context.Context, organizer auth.Principal, bookingID string) (Booking, error) {
	booking, err := s.queries.GetBooking(ctx, featureddb.GetBookingParams{ID: bookingID, OrganizerID: organizer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Booking{}, errBookingNotFound
	}
	if err != nil {
		return Booking{}, err
	}
	if booking.Status == "pending" || booking.Status == "expired" || booking.Status == "cancelled" {
		txn, err := s.paystack.Verify(ctx, booking.PaymentReference)
		if err != nil {
			slog.ErrorContext(ctx, "verifying a featured payment", "booking", booking.ID, "error", err)
			return Booking{}, apierr.New(502, "PAYMENT_CHECK_FAILED", "We couldn't check the payment just now. Try again in a moment.")
		}
		status, err := s.confirm(ctx, txn)
		if err != nil {
			return Booking{}, err
		}
		if status != "" {
			booking.Status = status
		}
	}
	return present(booking), nil
}

// Confirm settles a booking from what Paystack reported (verify or the
// webhook). A late payment whose places have gone since is refunded. The
// ledger rows written with it are the record of the payment.
func (s *Service) Confirm(ctx context.Context, txn paystack.Transaction) error {
	_, err := s.confirm(ctx, txn)
	return err
}

// confirm returns the booking's new status, or "" if nothing changed.
func (s *Service) confirm(ctx context.Context, txn paystack.Transaction) (string, error) {
	if txn.Status != "success" {
		return "", nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	booking, err := queries.LockBookingByReference(ctx, txn.Reference)
	if errors.Is(err, pgx.ErrNoRows) {
		slog.WarnContext(ctx, "a featured payment for an unknown booking", "reference", txn.Reference)
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if booking.Status != "pending" && booking.Status != "expired" && booking.Status != "cancelled" {
		return "", nil // already settled
	}
	fee := txn.ProcessorFee()
	paid := txn.AmountKobo == booking.AmountKobo && strings.EqualFold(txn.Currency, booking.Currency)
	if paid && booking.Status != "pending" {
		// The hold ran out: take the places again if they're still free.
		savepoint, err := tx.Begin(ctx)
		if err != nil {
			return "", err
		}
		if _, takeErr := s.queries.WithTx(savepoint).TakeDays(ctx, booking.ID); takeErr != nil {
			if err := savepoint.Rollback(ctx); err != nil {
				return "", err
			}
			paid = false
		} else if err := savepoint.Commit(ctx); err != nil {
			return "", err
		}
	}
	if paid {
		paidAt := txn.PaidAt
		if paidAt.IsZero() {
			paidAt = s.now()
		}
		err = queries.MarkBookingPaid(ctx, featureddb.MarkBookingPaidParams{BookingID: booking.ID, PaidAt: paidAt, ProcessorFeeKobo: fee})
	} else {
		if booking.Status == "pending" {
			if err := queries.ReleaseDays(ctx, booking.ID); err != nil {
				return "", err
			}
		}
		slog.WarnContext(ctx, "a featured payment can't be used and will be refunded", "booking", booking.ID, "amountKobo", txn.AmountKobo)
		err = queries.MarkBookingRefundDue(ctx, featureddb.MarkBookingRefundDueParams{BookingID: booking.ID, ProcessorFeeKobo: fee})
	}
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	if paid {
		return "paid", nil
	}
	return "refund_due", nil
}

// ExpireHolds gives back places held by bookings nobody paid for in time.
func (s *Service) ExpireHolds(ctx context.Context) (int, error) {
	expired, err := s.queries.ExpireBookings(ctx)
	if err != nil {
		return 0, err
	}
	for _, id := range expired {
		if err := s.queries.ReleaseDays(ctx, id); err != nil {
			return 0, err
		}
	}
	return len(expired), nil
}

// SendRefunds refunds payments that came too late to buy anything.
func (s *Service) SendRefunds(ctx context.Context) (int, error) {
	due, err := s.queries.RefundsDue(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, r := range due {
		if err := s.paystack.Refund(ctx, paystack.RefundRequest{Transaction: r.PaymentReference, AmountKobo: r.AmountKobo, Currency: r.Currency}); err != nil {
			slog.ErrorContext(ctx, "featured refund not accepted by Paystack", "booking", r.ID, "error", err)
			continue
		}
		if err := s.queries.BookingRefunded(ctx, r.ID); err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}
