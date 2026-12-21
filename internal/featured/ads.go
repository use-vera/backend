package featured

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/featured/featureddb"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/uploads"
)

// A banner is twice as wide as it's tall, so it fills the width of a phone
// without pushing Home off the screen. Smaller than this looks soft.
const (
	bannerMinWidth  = 1000
	bannerMinHeight = 500
	// How far from 2:1 is close enough: a pixel or two of cropping.
	bannerRatioSlack = 0.05
)

// ---- what's on offer ----

type Price struct {
	Days      int   `json:"days"`
	PriceKobo int64 `json:"priceKobo"`
}

type FormatDay struct {
	Day        string `json:"day"`
	PlacesLeft int32  `json:"placesLeft"`
	// YoursLeft is how many more the organizer themselves can take that day.
	YoursLeft int32 `json:"yoursLeft"`
	// Booked: the event asked about already has this day.
	Booked bool `json:"booked"`
}

type Format struct {
	Format       string `json:"format"`
	PlacesPerDay int32  `json:"placesPerDay"`
	OnSale       bool   `json:"onSale"`
	// FirstDay is the soonest a run can start: a banner needs a day, so the
	// team can look at it first.
	FirstDay string      `json:"firstDay"`
	Prices   []Price     `json:"prices"`
	Days     []FormatDay `json:"days"`
}

func (f Format) price(days int) (int64, bool) {
	for _, p := range f.Prices {
		if p.Days == days {
			return p.PriceKobo, true
		}
	}
	return 0, false
}

type BannerShape struct {
	MinWidth  int `json:"minWidth"`
	MinHeight int `json:"minHeight"`
}

// guidelines are the rules a banner is approved by, shown before anyone pays.
var guidelines = []string{
	"It's about this event, and the name, date, place and prices match it.",
	"The words are big enough to read on a phone, and there aren't many of them.",
	"The picture is sharp, not stretched or blurry.",
	"You have the right to use every photo, logo and artist in it.",
	"Nothing misleading: no guests who aren't confirmed, and no offers you can't honour.",
	"No nudity, violence, hate, or anything illegal. Alcohol only for events that are 18 and over.",
}

type Options struct {
	Formats []Format    `json:"formats"`
	Banner  BannerShape `json:"banner"`
	// Guidelines are what the team checks a banner against.
	Guidelines []string `json:"guidelines"`
}

// firstDay is the soonest a format's run can start.
func firstDay(format string, now time.Time) time.Time {
	if format == FormatBanner || now.In(lagos).Hour() >= lateHour {
		return today(now).AddDate(0, 0, 1)
	}
	return today(now)
}

func (s *Service) formats(ctx context.Context) ([]Format, error) {
	rows, err := s.queries.AdFormats(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]Format, 0, len(rows))
	for _, row := range rows {
		f := Format{Format: row.Format, PlacesPerDay: row.PlacesPerDay, OnSale: row.OnSale, Prices: []Price{}, Days: []FormatDay{},
			FirstDay: firstDay(row.Format, now).Format(time.DateOnly)}
		if err := json.Unmarshal(row.Prices, &f.Prices); err != nil {
			return nil, fmt.Errorf("featured: reading %s prices: %w", row.Format, err)
		}
		out = append(out, f)
	}
	return out, nil
}

// Options is every format with its prices and the places left on each day
// from a date. Two queries.
func (s *Service) Options(ctx context.Context, organizer auth.Principal, from string, days int, eventID string) (Options, error) {
	first := today(s.now())
	if from != "" {
		parsed, err := time.Parse(time.DateOnly, from)
		if err != nil {
			return Options{}, invalid("from", "Use a date like 2027-01-31.")
		}
		first = parsed
	}
	days = min(max(days, 1), 60)
	var event *string
	if eventID != "" {
		if !uuidLike.MatchString(eventID) {
			return Options{}, errEventNotFound
		}
		event = &eventID
	}
	formats, err := s.formats(ctx)
	if err != nil {
		return Options{}, err
	}
	rows, err := s.queries.Availability(ctx, featureddb.AvailabilityParams{OrganizerID: organizer.UserID, FirstDay: first, Days: int32(days), EventID: event}) // #nosec G115 -- 1..60
	if err != nil {
		return Options{}, err
	}
	for i := range formats {
		for _, row := range rows {
			if row.Format == formats[i].Format {
				formats[i].Days = append(formats[i].Days, FormatDay{
					Day: row.Day.Format(time.DateOnly), PlacesLeft: row.PlacesLeft, YoursLeft: max(MaxPlacesEach-row.Mine, 0), Booked: row.Booked,
				})
			}
		}
	}
	return Options{Formats: formats, Banner: BannerShape{MinWidth: bannerMinWidth, MinHeight: bannerMinHeight}, Guidelines: guidelines}, nil
}

// ---- booking ----

// PromoteInput is what an organizer picks: which formats, when and for how long.
type PromoteInput struct {
	Formats []string `json:"formats"`
	// FirstDay left out starts as soon as the formats allow.
	FirstDay string `json:"firstDay"`
	Days     int    `json:"days"`
	// BannerUploadID is the banner's picture, uploaded for ad_banner.
	BannerUploadID string `json:"bannerUploadId"`
	// BannerPosition crops a picture that isn't 2:1 yet: how far along it the
	// frame sits, from 0 (left, or top) to 1. Without it, the shape must fit.
	BannerPosition *float64 `json:"bannerPosition"`
	// RenewsID is an earlier ad of theirs for this event: its approved banner
	// runs again without a new picture or another review.
	RenewsID  string          `json:"renewsId"`
	ReturnURL string          `json:"returnUrl"`
	PayWith   payments.Choice `json:"payWith"`
}

// Promote books places for an event in one or both formats, for one of the
// lengths on offer, in one payment.
func (s *Service) Promote(ctx context.Context, organizer auth.Principal, eventID string, in PromoteInput) (Booking, error) {
	picked := slices.Clone(in.Formats)
	slices.Sort(picked)
	picked = slices.Compact(picked)
	if len(picked) == 0 {
		return Booking{}, invalid("formats", "Pick featured, banner or both.")
	}
	formats, err := s.formats(ctx)
	if err != nil {
		return Booking{}, err
	}
	var amount, bannerKobo int64
	for _, name := range picked {
		i := slices.IndexFunc(formats, func(f Format) bool { return f.Format == name })
		if i < 0 {
			return Booking{}, invalid("formats", "Pick featured, banner or both.")
		}
		if !formats[i].OnSale {
			return Booking{}, apierr.Conflict("AD_NOT_ON_SALE", "That isn't available yet.")
		}
		price, ok := formats[i].price(in.Days)
		if !ok {
			return Booking{}, invalid("days", "Pick one of the lengths on offer.")
		}
		amount += price
		if name == FormatBanner {
			bannerKobo = price
		}
	}
	wantsBanner := slices.Contains(picked, FormatBanner)
	var renewed *bannerImage
	if in.RenewsID != "" && wantsBanner && in.BannerUploadID == "" {
		if !uuidLike.MatchString(in.RenewsID) {
			return Booking{}, errBookingNotFound
		}
		row, err := s.queries.BannerToRenew(ctx, featureddb.BannerToRenewParams{BookingID: in.RenewsID, OrganizerID: organizer.UserID, EventID: eventID})
		if errors.Is(err, pgx.ErrNoRows) {
			return Booking{}, apierr.Conflict("BANNER_NOT_APPROVED", "That banner was never approved, so it needs a picture.")
		}
		if err != nil {
			return Booking{}, err
		}
		renewed = &bannerImage{url: row.BannerUrl, uploadID: row.BannerUploadID, approved: true}
	}
	// A new picture needs a day to be looked at.
	needsReview := wantsBanner && renewed == nil
	first := today(s.now())
	if needsReview {
		first = firstDay(FormatBanner, s.now())
	}
	if in.FirstDay != "" {
		if first, err = time.Parse(time.DateOnly, in.FirstDay); err != nil {
			return Booking{}, invalid("firstDay", "Use a date like 2027-01-31.")
		}
		if first.Before(today(s.now()).AddDate(0, 0, 1)) && needsReview {
			return Booking{}, invalid("firstDay", "A banner can start from tomorrow, so there's time to check it.")
		}
	}
	if needsReview != (in.BannerUploadID != "") {
		return Booking{}, invalid("bannerUploadId", "A banner needs a picture, and only a banner has one.")
	}
	return s.place(ctx, organizer, eventID, order{
		formats: picked, first: first, days: in.Days, amountKobo: amount, bannerKobo: bannerKobo, bannerUploadID: in.BannerUploadID, bannerPosition: in.BannerPosition, renewed: renewed, returnURL: in.ReturnURL, payWith: in.PayWith,
	})
}

// Book features an event for any number of days, at the one-day price for
// each: how apps from before banners buy it.
func (s *Service) Book(ctx context.Context, organizer auth.Principal, eventID string, in BookInput) (Booking, error) {
	first, err := time.Parse(time.DateOnly, in.FirstDay)
	if err != nil {
		return Booking{}, invalid("firstDay", "Use a date like 2027-01-31.")
	}
	formats, err := s.formats(ctx)
	if err != nil {
		return Booking{}, err
	}
	i := slices.IndexFunc(formats, func(f Format) bool { return f.Format == FormatFeatured })
	if i < 0 || !formats[i].OnSale {
		return Booking{}, apierr.Conflict("AD_NOT_ON_SALE", "That isn't available yet.")
	}
	perDay, ok := formats[i].price(1)
	if !ok {
		return Booking{}, apierr.Conflict("AD_NOT_ON_SALE", "That isn't available yet.")
	}
	return s.place(ctx, organizer, eventID, order{
		formats: []string{FormatFeatured}, first: first, days: in.Days, amountKobo: perDay * int64(in.Days), returnURL: in.ReturnURL, payWith: in.PayWith,
	})
}

// Bought from this hour (in Lagos), a run meant to start today starts
// tomorrow: what's left of the evening isn't a day.
const lateHour = 18

// fairStart moves a run that would start late today to tomorrow. Not if the
// event would be over before the run was: then tonight is all there is.
func fairStart(first time.Time, days int, eventEnds, now time.Time) time.Time {
	if !first.Equal(today(now)) || now.In(lagos).Hour() < lateHour {
		return first
	}
	if tomorrow := first.AddDate(0, 0, 1); !tomorrow.AddDate(0, 0, days-1).After(eventEnds) {
		return tomorrow
	}
	return first
}

// order is a checked choice, priced.
type order struct {
	formats        []string
	first          time.Time
	days           int
	amountKobo     int64
	bannerKobo     int64
	bannerUploadID string
	bannerPosition *float64
	renewed        *bannerImage
	returnURL      string
	payWith        payments.Choice
}

// place holds an order's places and starts the payment. The places are taken
// in the same transaction as the booking, so two organizers can never both
// get a day's last one.
func (s *Service) place(ctx context.Context, organizer auth.Principal, eventID string, o order) (Booking, error) {
	event, err := s.event(ctx, organizer, eventID)
	if err != nil {
		return Booking{}, err
	}
	if event.Status != "published" {
		return Booking{}, apierr.Conflict("EVENT_NOT_LIVE", "Publish the event before featuring it.")
	}
	if o.days < 1 || o.days > MaxDays {
		return Booking{}, invalid("days", fmt.Sprintf("Book 1 to %d days at a time.", MaxDays))
	}
	if o.first.Before(today(s.now())) {
		return Booking{}, invalid("firstDay", "Pick today or a day after.")
	}
	o.first = fairStart(o.first, o.days, today(event.LastEndsAt), s.now())
	last := o.first.AddDate(0, 0, o.days-1)
	if last.After(today(event.LastEndsAt)) {
		return Booking{}, invalid("days", "Feature the event only on days before it's over.")
	}
	if !s.paystack.Configured() {
		return Booking{}, errNoPayments
	}
	callback, err := s.returnURL(o.returnURL)
	if err != nil {
		return Booking{}, err
	}
	if err := s.paystack.Check(ctx, organizer.UserID, o.payWith); err != nil {
		return Booking{}, err
	}
	banner := o.renewed
	if banner == nil {
		if banner, err = s.banner(ctx, organizer, o.bannerUploadID, o.bannerPosition); err != nil {
			return Booking{}, err
		}
	}
	if err := s.dropUnpaid(ctx, organizer, eventID, o, last); err != nil {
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
	params := featureddb.CreateBookingParams{
		EventID: eventID, OrganizerID: organizer.UserID, FirstDay: o.first, Days: int32(o.days), // #nosec G115 -- 1..30
		AmountKobo: o.amountKobo, PaymentReference: reference, ExpiresAt: s.now().Add(holdFor), Formats: o.formats, BannerKobo: o.bannerKobo,
	}
	if banner != nil {
		review := "waiting"
		if banner.approved {
			review = "approved"
		}
		params.BannerUploadID, params.BannerUrl, params.Review = banner.uploadID, &banner.url, &review
		if len(banner.unclaimed) > 0 {
			if err := s.uploads.Claim(ctx, tx, organizer, banner.unclaimed); err != nil {
				return Booking{}, err
			}
		}
	}
	booking, err := queries.CreateBooking(ctx, params)
	if err != nil {
		return Booking{}, err
	}
	if err := s.takePlaces(ctx, queries, organizer.UserID, booking.ID); err != nil {
		return Booking{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Booking{}, err
	}

	started, err := s.paystack.Start(ctx, payments.Request{UserID: organizer.UserID, Choice: o.payWith, InitializeRequest: paystack.InitializeRequest{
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

// takePlaces takes a booking's places inside its transaction, or says why
// it can't. After an error the transaction has to be undone.
func (s *Service) takePlaces(ctx context.Context, queries *featureddb.Queries, organizerID, bookingID string) error {
	if err := queries.LockOrganizerAds(ctx, organizerID); err != nil {
		return err
	}
	over, err := queries.OverOrganizerLimit(ctx, featureddb.OverOrganizerLimitParams{BookingID: bookingID, MaxPlaces: MaxPlacesEach})
	if err != nil {
		return err
	}
	if over {
		return apierr.Conflict("AD_LIMIT", fmt.Sprintf("You can have %d events in the same place on one day. Pick other days.", MaxPlacesEach))
	}
	got, err := queries.TakeDays(ctx, bookingID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // featured_slots' key: the event already has the day
		return apierr.Conflict("ALREADY_FEATURED", "The event is already featured on one of those days.")
	}
	if err != nil {
		return err
	}
	if got.Taken < got.Wanted {
		return apierr.Conflict("FEATURED_FULL", "One of those days is fully booked. Check which days have places.")
	}
	return nil
}

// dropUnpaid lets an organizer try again after closing the payment page:
// their own unpaid booking for the same days would otherwise block them
// until its hold ran out. Each is checked with Paystack first, so one that
// was paid for after all is kept.
func (s *Service) dropUnpaid(ctx context.Context, organizer auth.Principal, eventID string, o order, last time.Time) error {
	unpaid, err := s.queries.UnpaidOnSameDays(ctx, featureddb.UnpaidOnSameDaysParams{
		EventID: eventID, OrganizerID: organizer.UserID, Formats: o.formats, FirstDay: o.first, LastDay: last,
	})
	if err != nil {
		return err
	}
	for _, earlier := range unpaid {
		if earlier.AuthorizationUrl == nil {
			// Being started right now, or a saved card Paystack hasn't answered for.
			return apierr.Conflict("PAYMENT_PENDING", "We're still waiting to hear about your last payment. Check again in a moment.")
		}
		txn, err := s.paystack.Verify(ctx, earlier.PaymentReference)
		if err != nil {
			slog.ErrorContext(ctx, "checking an earlier featured payment", "booking", earlier.ID, "error", err)
			return apierr.New(502, "PAYMENT_CHECK_FAILED", "We couldn't check your last payment just now. Try again in a moment.")
		}
		if txn.Status == "success" {
			if _, err := s.confirm(ctx, txn); err != nil {
				return err
			}
			continue
		}
		s.cancel(ctx, earlier.ID)
	}
	return nil
}

// bannerImage is a checked banner picture. unclaimed is empty for one
// carried over from an earlier try.
type bannerImage struct {
	url      string
	uploadID *string
	// approved: the team has already said yes to this very picture.
	approved  bool
	unclaimed []uploads.Media
}

func (s *Service) banner(ctx context.Context, organizer auth.Principal, uploadID string, position *float64) (*bannerImage, error) {
	if uploadID == "" {
		return nil, nil
	}
	if s.uploads == nil {
		return nil, apierr.New(503, "UPLOADS_UNAVAILABLE", "Uploading isn't available right now.")
	}
	if !uuidLike.MatchString(uploadID) {
		return nil, invalid("bannerUploadId", "That upload doesn't exist.")
	}
	if position != nil && (*position < 0 || *position > 1) {
		return nil, invalid("bannerPosition", "The position goes from 0 to 1.")
	}
	url, err := s.queries.ReusableBanner(ctx, featureddb.ReusableBannerParams{UploadID: uploadID, OrganizerID: organizer.UserID})
	if err == nil {
		return &bannerImage{url: url, uploadID: &uploadID}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	media, err := s.uploads.Check(ctx, organizer, uploads.PurposeAdBanner, []string{uploadID})
	if err != nil {
		return nil, err
	}
	url = deliverBanner(media[0].URL, "")
	if !bannerFits(media[0].Width, media[0].Height) {
		if cropped, ok := cropBanner(media[0], position); ok {
			return &bannerImage{url: cropped, uploadID: &uploadID, unclaimed: media}, nil
		}
		return nil, apierr.BadRequest("BANNER_SHAPE", fmt.Sprintf("A banner is twice as wide as it's tall, at least %d by %d pixels.", bannerMinWidth, bannerMinHeight)).
			WithDetails(map[string]string{"field": "bannerUploadId"})
	}
	return &bannerImage{url: url, uploadID: &uploadID, unclaimed: media}, nil
}

// cropBanner cuts a big enough picture down to 2:1 where the organizer put
// the frame. The original stays as uploaded: Cloudinary crops it on the way out.
func cropBanner(m uploads.Media, position *float64) (string, bool) {
	if position == nil || m.Width == nil || m.Height == nil || *m.Width < bannerMinWidth || *m.Height < bannerMinHeight {
		return "", false
	}
	width := min(*m.Width, *m.Height*2)
	height := width / 2
	x, y := int32(math.Round(float64(*m.Width-width)**position)), int32(math.Round(float64(*m.Height-height)**position))
	return deliverBanner(m.URL, fmt.Sprintf("c_crop,h_%d,w_%d,x_%d,y_%d/", height, width, x, y)), true
}

// deliverBanner is the address a banner is shown from: cropped if asked, no
// bigger than any screen needs, and in a format the viewer can open. An
// iPhone's HEIC photo shows in no browser but Safari as it was uploaded.
func deliverBanner(url, crop string) string {
	const delivery = "/image/upload/"
	return strings.Replace(url, delivery, delivery+crop+"c_limit,w_1600,f_auto,q_auto/", 1)
}

func bannerFits(width, height *int32) bool {
	if width == nil || height == nil || *width < bannerMinWidth || *height < bannerMinHeight {
		return false
	}
	ratio := float64(*width) / float64(*height)
	return ratio > 2*(1-bannerRatioSlack) && ratio < 2*(1+bannerRatioSlack)
}

// ---- an organizer's own ----

// Ad is one of an organizer's bookings and where it stands.
type Ad struct {
	Booking
	EventName     string `json:"eventName"`
	EventImageURL string `json:"eventImageUrl"`
	LastDay       string `json:"lastDay"`
	// State: paying, in_review or refused (a banner alone, waiting on the
	// team or turned down), scheduled, live, ended, or refunding / refunded
	// for one whose days were gone by the time it was paid for, or a banner
	// that never ran. When both
	// formats were bought, this is the featured one's; review has the banner's.
	State string `json:"state"`
	// BannerKobo is the banner's part of what was paid.
	BannerKobo int64 `json:"bannerKobo"`
	Results
}

// Results is how an ad has done so far.
type Results struct {
	Views  int64 `json:"views"`
	Clicks int64 `json:"clicks"`
	// Visits is how many people reached the event's page through it.
	Visits int64 `json:"visits"`
	// Purchases, and the tickets and money in them, are by people who came
	// through it in the week before they bought.
	Purchases   int64 `json:"purchases"`
	TicketsSold int64 `json:"ticketsSold"`
	SalesKobo   int64 `json:"salesKobo"`
}

// MyAd is an ad as its organizer sees it.
type MyAd struct {
	Ad
	// EventStartsAt is its next date, and EventCity where, as its banner says.
	EventStartsAt time.Time `json:"eventStartsAt"`
	EventCity     string    `json:"eventCity"`
	// CanRenew: the event is still on after the run, so it can carry on.
	CanRenew bool `json:"canRenew"`
}

func adState(b featureddb.FeaturedBooking, now time.Time) string {
	switch b.Status {
	case "pending":
		return "paying"
	case "refund_due":
		return "refunding"
	case "refunded":
		return "refunded"
	}
	day := today(now)
	if b.RefundState != nil && !slices.Contains(b.Formats, FormatFeatured) {
		if *b.RefundState == "sent" {
			return "refunded"
		}
		return "refunding"
	}
	ended := day.After(b.FirstDay.AddDate(0, 0, int(b.Days)-1))
	bannerOnly := b.Review != nil && !slices.Contains(b.Formats, FormatFeatured)
	switch {
	case bannerOnly && *b.Review == "refused":
		return "refused"
	case bannerOnly && *b.Review == "waiting" && !ended:
		return "in_review"
	case day.Before(b.FirstDay):
		return "scheduled"
	case ended:
		return "ended"
	}
	return "live"
}

func presentAd(b featureddb.FeaturedBooking, eventName, eventImage string, now time.Time) Ad {
	return Ad{Booking: present(b), BannerKobo: b.BannerKobo, EventName: eventName, EventImageURL: eventImage,
		LastDay: b.FirstDay.AddDate(0, 0, int(b.Days)-1).Format(time.DateOnly), State: adState(b, now)}
}

// Ads lists what an organizer has bought across their events, newest first.
func (s *Service) Ads(ctx context.Context, organizer auth.Principal) ([]MyAd, error) {
	return s.myAds(ctx, organizer.UserID, nil)
}

func (s *Service) myAds(ctx context.Context, organizerID string, bookingID *string) ([]MyAd, error) {
	rows, err := s.queries.MyAds(ctx, featureddb.MyAdsParams{OrganizerID: organizerID, BookingID: bookingID})
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]MyAd, 0, len(rows))
	for _, row := range rows {
		b := row.FeaturedBooking
		ad := MyAd{Ad: presentAd(b, row.EventName, row.EventImageUrl, now), EventStartsAt: row.EventStartsAt, EventCity: row.EventCity}
		ad.Results = Results{Views: row.Views, Clicks: row.Clicks, Visits: row.Visits, Purchases: row.Purchases, TicketsSold: row.TicketsSold, SalesKobo: row.SalesKobo}
		next := b.FirstDay.AddDate(0, 0, int(b.Days))
		if next.Before(today(now)) {
			next = today(now)
		}
		ad.CanRenew = row.EventStatus == "published" && !next.After(today(row.EventEndsAt)) &&
			(ad.State == "live" || ad.State == "ended") && (b.Review == nil || *b.Review == "approved")
		out = append(out, ad)
	}
	return out, nil
}
