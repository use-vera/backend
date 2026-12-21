// Package featured sells days on Home: an organizer pays to promote an event
// as a featured event, a banner, or both. Each format has a fixed number of
// places a day (Lagos days), paid through Paystack like tickets. The money
// is Vera's revenue.
package featured

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/featured/featureddb"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/uploads"
)

const (
	FormatFeatured = "featured"
	FormatBanner   = "banner"
	// MaxPlacesEach is how many places of a format one organizer can have on
	// the same day, so nobody can buy the whole of Home.
	MaxPlacesEach = 2
	MaxDays       = 30
	holdFor       = 30 * time.Minute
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
	uploads    Uploads
	team       Team
	now        func() time.Time
}

// Uploads checks a banner's picture and marks it used.
type Uploads interface {
	Check(ctx context.Context, owner auth.Principal, purpose uploads.Purpose, ids []string) ([]uploads.Media, error)
	Claim(ctx context.Context, tx pgx.Tx, owner auth.Principal, media []uploads.Media) error
}

// SetClock changes what the service thinks the time is, for tests.
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// SetUploads plugs in where banner pictures come from. Without it, banners can't be booked.
func (s *Service) SetUploads(uploads Uploads) { s.uploads = uploads }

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

// Availability is how many featured places are left on each day from a date.
// Options says the same for every format; this one is for apps from before
// there was more than one.
func (s *Service) Availability(ctx context.Context, organizer auth.Principal, from string, days int) (Availability, error) {
	options, err := s.Options(ctx, organizer, from, days, "")
	if err != nil {
		return Availability{}, err
	}
	for _, f := range options.Formats {
		if f.Format != FormatFeatured {
			continue
		}
		perDay, _ := f.price(1)
		out := Availability{PricePerDayKobo: perDay, Days: make([]Day, 0, len(f.Days))}
		for _, d := range f.Days {
			out.Days = append(out.Days, Day{Day: d.Day, Left: d.PlacesLeft})
		}
		return out, nil
	}
	return Availability{}, errors.New("featured: the featured format is missing its settings")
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
	// Formats is what was bought: featured, banner or both.
	Formats   []string `json:"formats"`
	BannerURL *string  `json:"bannerUrl"`
	// Review is where a banner's picture stands with the team: waiting,
	// approved or refused (ReviewNote says why). Null without a banner.
	Review     *string `json:"review"`
	ReviewNote string  `json:"reviewNote"`
	// RefundState is due or sent for a banner that never ran, and RefundKobo
	// what goes back.
	RefundState *string `json:"refundState"`
	RefundKobo  int64   `json:"refundKobo"`
}

func present(b featureddb.FeaturedBooking) Booking {
	return Booking{
		ID: b.ID, EventID: b.EventID, FirstDay: b.FirstDay.Format(time.DateOnly), Days: b.Days, AmountKobo: b.AmountKobo,
		Currency: b.Currency, Status: b.Status, Reference: b.PaymentReference, AuthorizationURL: b.AuthorizationUrl,
		HoldExpiresAt: b.ExpiresAt, PaidAt: b.PaidAt, CreatedAt: b.CreatedAt,
		Formats: b.Formats, BannerURL: b.BannerUrl, Review: b.Review, ReviewNote: b.ReviewNote,
		RefundState: b.RefundState, RefundKobo: b.RefundKobo,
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
		if takeErr := s.takePlaces(ctx, s.queries.WithTx(savepoint), booking.OrganizerID, booking.ID); takeErr != nil {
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
		if err == nil && booking.Review != nil && *booking.Review == "waiting" {
			err = s.askTeam(ctx, tx, booking.ID, booking.FirstDay)
		}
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

// SendRefunds refunds payments that came too late to buy anything, and
// banners that never ran.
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
	banners, err := s.sendBannerRefunds(ctx)
	return sent + banners, err
}
