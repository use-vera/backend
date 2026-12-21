package featured

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/featured/featureddb"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/paystack"
)

// Notifier tells an organizer what the team decided.
type Notifier interface {
	Send(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) (int, error)
}

// Emails queues mail inside the caller's transaction.
type Emails interface {
	EnqueueEmails(ctx context.Context, tx pgx.Tx, messages []mail.Message) error
}

// Team is how banners reach the people who review them, and how their
// answers get back.
type Team struct {
	Notifier Notifier
	Emails   Emails
	// AdminURL is where the admin lives, for the link in the email.
	AdminURL string
}

// SetTeam plugs in the review side.
func (s *Service) SetTeam(team Team) { s.team = team }

// askTeam emails everyone on the team that a banner is waiting.
func (s *Service) askTeam(ctx context.Context, tx pgx.Tx, bookingID string, firstDay time.Time) error {
	if s.team.Emails == nil {
		return nil
	}
	queries := s.queries.WithTx(tx)
	to, err := queries.TeamEmails(ctx)
	if err != nil || len(to) == 0 {
		return err
	}
	banner, err := queries.BannerToReview(ctx, bookingID)
	if err != nil {
		return err
	}
	link := ""
	if s.team.AdminURL != "" {
		link = strings.TrimRight(s.team.AdminURL, "/") + "/ads/" + bookingID
	}
	messages := make([]mail.Message, 0, len(to))
	for _, email := range to {
		messages = append(messages, mail.BannerWaiting(email, banner.EventName, banner.OrganizerName, firstDay.Format("Mon 2 Jan"), link))
	}
	return s.team.Emails.EnqueueEmails(ctx, tx, messages)
}

func (s *Service) tell(ctx context.Context, tx pgx.Tx, organizerID, eventID, bookingID, title, body string) error {
	if s.team.Notifier == nil {
		return nil
	}
	_, err := s.team.Notifier.Send(ctx, tx, notify.Notification{
		UserID: organizerID, EventID: eventID, Kind: notify.KindAdUpdate, Title: title, Body: body,
		Data: map[string]string{"eventId": eventID, "adId": bookingID},
	})
	return err
}

// ---- what the team sees ----

// TeamAd is a booking as the team sees it.
type TeamAd struct {
	Ad
	EventStatus    string     `json:"eventStatus"`
	EventCity      string     `json:"eventCity"`
	OrganizerName  string     `json:"organizerName"`
	OrganizerEmail string     `json:"organizerEmail"`
	ReviewerName   *string    `json:"reviewerName"`
	ReviewedAt     *time.Time `json:"reviewedAt"`
}

type Totals struct {
	Waiting      int32 `json:"waiting"`
	LiveBanners  int32 `json:"liveBanners"`
	LiveFeatured int32 `json:"liveFeatured"`
	// MonthKobo is what's been paid this month, less what went back.
	MonthKobo int64 `json:"monthKobo"`
}

// Showing are the lists the team can ask for.
var showings = []string{"waiting", "live", "scheduled", "ended", "all"}

func (s *Service) teamAds(ctx context.Context, showing string, bookingID *string) ([]TeamAd, error) {
	now := s.now()
	rows, err := s.queries.AdsForTeam(ctx, featureddb.AdsForTeamParams{Showing: showing, Today: today(now), BookingID: bookingID})
	if err != nil {
		return nil, err
	}
	out := make([]TeamAd, 0, len(rows))
	for _, r := range rows {
		b := r.FeaturedBooking
		ad := presentAd(b, r.EventName, r.EventImageUrl, now)
		ad.Results = Results{Views: r.Views, Clicks: r.Clicks, Visits: r.Visits, Purchases: r.Purchases, TicketsSold: r.TicketsSold, SalesKobo: r.SalesKobo}
		out = append(out, TeamAd{
			Ad: ad, EventStatus: r.EventStatus, EventCity: r.EventCity,
			OrganizerName: r.OrganizerName, OrganizerEmail: r.OrganizerEmail, ReviewerName: r.ReviewerName, ReviewedAt: b.ReviewedAt,
		})
	}
	return out, nil
}

// TeamAds is one of the team's lists, and the totals above it.
func (s *Service) TeamAds(ctx context.Context, showing string) ([]TeamAd, Totals, error) {
	if !slices.Contains(showings, showing) {
		return nil, Totals{}, invalid("show", "Pick waiting, live, scheduled, ended or all.")
	}
	items, err := s.teamAds(ctx, showing, nil)
	if err != nil {
		return nil, Totals{}, err
	}
	totals, err := s.queries.AdTotals(ctx, today(s.now()))
	if err != nil {
		return nil, Totals{}, err
	}
	return items, Totals(totals), nil
}

func (s *Service) TeamAd(ctx context.Context, bookingID string) (TeamAd, error) {
	items, err := s.teamAds(ctx, "all", &bookingID)
	if err != nil {
		return TeamAd{}, err
	}
	if len(items) == 0 {
		return TeamAd{}, errBookingNotFound
	}
	return items[0], nil
}

// ---- reviewing ----

const maxNote = 300

// Review is the team's answer to a banner. A refusal needs a reason, which
// the organizer reads as it's written. An answer can be changed: an approved
// banner taken down, or a refused one let through.
func (s *Service) Review(ctx context.Context, reviewerID, bookingID string, approve bool, note string) error {
	note = strings.TrimSpace(note)
	if len([]rune(note)) > maxNote {
		return invalid("note", fmt.Sprintf("Keep the reason under %d characters.", maxNote))
	}
	review := "approved"
	if !approve {
		review = "refused"
		if note == "" {
			return invalid("note", "Say why, so the organizer can fix it.")
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).ReviewBanner(ctx, featureddb.ReviewBannerParams{BookingID: bookingID, Review: review, Note: note, ReviewerID: reviewerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return apierr.Conflict("NOT_REVIEWABLE", "This one has no banner to answer, or its money is already going back.")
	}
	if err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: reviewerID, Action: "ad." + review, SubjectType: "featured_booking", SubjectID: bookingID,
		Metadata: map[string]any{"note": note}}); err != nil {
		return err
	}
	title, body := "Your banner is approved", "It shows on Vera from "+row.FirstDay.Format("Mon 2 Jan")+", for "+row.EventName+"."
	if !row.FirstDay.After(today(s.now())) {
		body = "It's showing on Vera now, for " + row.EventName + "."
	}
	if !approve {
		title, body = "Your banner needs a change", note+" Send a new picture, or take your money back."
	}
	if err := s.tell(ctx, tx, row.OrganizerID, row.EventID, bookingID, title, body); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ReplaceBanner swaps a banner's picture for a new one, which the team looks
// at afresh.
func (s *Service) ReplaceBanner(ctx context.Context, organizer auth.Principal, bookingID, uploadID string, position *float64) (Booking, error) {
	if uploadID == "" {
		return Booking{}, invalid("bannerUploadId", "Add the new picture.")
	}
	banner, err := s.banner(ctx, organizer, uploadID, position)
	if err != nil {
		return Booking{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Booking{}, err
	}
	defer tx.Rollback(ctx)
	booking, err := s.queries.WithTx(tx).ReplaceBanner(ctx, featureddb.ReplaceBannerParams{
		BookingID: bookingID, OrganizerID: organizer.UserID, UploadID: uploadID, BannerUrl: banner.url, Today: today(s.now()),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Booking{}, apierr.Conflict("BANNER_FIXED", "That banner can't be changed: it's approved, over, or being refunded.")
	}
	if err != nil {
		return Booking{}, err
	}
	if s.uploads != nil {
		if err := s.uploads.Claim(ctx, tx, organizer, banner.unclaimed); err != nil {
			return Booking{}, err
		}
	}
	if err := s.askTeam(ctx, tx, booking.ID, booking.FirstDay); err != nil {
		return Booking{}, err
	}
	return present(booking), tx.Commit(ctx)
}

// ---- money back ----

// GiveBack refunds a refused banner to an organizer who'd rather have the
// money. A featured place bought with it keeps running.
func (s *Service) GiveBack(ctx context.Context, organizer auth.Principal, bookingID string) (Booking, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Booking{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	booking, err := queries.GiveBackBanner(ctx, featureddb.GiveBackBannerParams{BookingID: bookingID, OrganizerID: organizer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Booking{}, apierr.Conflict("NOT_REFUNDABLE", "Only a banner that was turned down can be refunded.")
	}
	if err != nil {
		return Booking{}, err
	}
	if err := queries.ReleaseBannerDays(ctx, bookingID); err != nil {
		return Booking{}, err
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: organizer.UserID, Action: "ad.refund_asked", SubjectType: "featured_booking", SubjectID: bookingID,
		Metadata: map[string]any{"amountKobo": booking.RefundKobo}}); err != nil {
		return Booking{}, err
	}
	return present(booking), tx.Commit(ctx)
}

// ReturnUnshown refunds banners whose days went by without them ever being
// approved, whoever was slow.
func (s *Service) ReturnUnshown(ctx context.Context) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := s.queries.WithTx(tx).GiveBackUnshownBanners(ctx, today(s.now()))
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		if err := s.tell(ctx, tx, r.OrganizerID, r.EventID, r.ID, "Your banner money is coming back",
			"Your banner for "+r.EventName+" never ran, so "+mail.Naira(r.RefundKobo)+" is on its way back to you."); err != nil {
			return 0, err
		}
	}
	return len(rows), tx.Commit(ctx)
}

func (s *Service) sendBannerRefunds(ctx context.Context) (int, error) {
	due, err := s.queries.BannerRefundsDue(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, r := range due {
		if err := s.paystack.Refund(ctx, paystack.RefundRequest{Transaction: r.PaymentReference, AmountKobo: r.RefundKobo, Currency: r.Currency}); err != nil {
			slog.ErrorContext(ctx, "banner refund not accepted by Paystack", "booking", r.ID, "error", err)
			continue
		}
		if err := s.queries.BannerRefunded(ctx, r.ID); err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}

// ---- prices and places ----

// Lengths a run can be sold for.
var lengths = []int{1, 3, 7, 14, 30}

type FormatSettings struct {
	PlacesPerDay int     `json:"placesPerDay"`
	OnSale       bool    `json:"onSale"`
	Prices       []Price `json:"prices"`
}

// Settings is every format's places, prices and whether it's on sale.
func (s *Service) Settings(ctx context.Context) ([]Format, error) { return s.formats(ctx) }

// SaveSettings changes what's on offer from now on. Runs already bought keep
// their price and their places.
func (s *Service) SaveSettings(ctx context.Context, adminID, format string, in FormatSettings) error {
	if format != FormatFeatured && format != FormatBanner {
		return apierr.NotFound("There's no such kind of ad.")
	}
	if in.PlacesPerDay < 1 || in.PlacesPerDay > 50 {
		return invalid("placesPerDay", "Between 1 and 50 places a day.")
	}
	type row struct {
		Days      int   `json:"days"`
		PriceKobo int64 `json:"price_kobo"`
	}
	rows := make([]row, 0, len(in.Prices))
	for _, p := range in.Prices {
		if !slices.Contains(lengths, p.Days) || slices.ContainsFunc(rows, func(r row) bool { return r.Days == p.Days }) {
			return invalid("prices", "One price each for 1, 3, 7, 14 and 30 days.")
		}
		if p.PriceKobo < 10_000 || p.PriceKobo > 1_000_000_000 || p.PriceKobo%100 != 0 {
			return invalid("prices", "Each price is a whole number of naira, ₦100 or more.")
		}
		rows = append(rows, row(p))
	}
	if len(rows) != len(lengths) {
		return invalid("prices", "One price each for 1, 3, 7, 14 and 30 days.")
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if _, err := queries.SaveAdFormat(ctx, featureddb.SaveAdFormatParams{Format: format, PlacesPerDay: int32(in.PlacesPerDay), OnSale: in.OnSale}); err != nil { // #nosec G115 -- 1..50
		return err
	}
	if err := queries.ClearAdPrices(ctx, format); err != nil {
		return err
	}
	if err := queries.SaveAdPrices(ctx, featureddb.SaveAdPricesParams{Format: format, Prices: encoded}); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: adminID, Action: "ad.settings_changed", SubjectType: "ad_format", SubjectID: format,
		Metadata: map[string]any{"placesPerDay": in.PlacesPerDay, "onSale": in.OnSale, "prices": in.Prices}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
