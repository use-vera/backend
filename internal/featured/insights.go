package featured

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/featured/featureddb"
	"github.com/use-vera/backend/internal/mail"
)

// What an organizer learns about their ads: the numbers while they look, and
// a word when one starts, is about to end, and has ended.

// FormatResults is how one format of an ad has done, and what it cost.
type FormatResults struct {
	Format    string `json:"format"`
	SpentKobo int64  `json:"spentKobo"`
	Results
}

// DayResults is an ad on one day.
type DayResults struct {
	Day       string `json:"day"`
	Views     int64  `json:"views"`
	Clicks    int64  `json:"clicks"`
	Visits    int64  `json:"visits"`
	Purchases int64  `json:"purchases"`
}

// Insights is everything an ad has done, by format and by day.
type Insights struct {
	Formats []FormatResults `json:"formats"`
	Days    []DayResults    `json:"days"`
}

// MyInsights is an organizer's own ad in full.
func (s *Service) MyInsights(ctx context.Context, organizer auth.Principal, bookingID string) (MyAd, Insights, error) {
	ads, err := s.myAds(ctx, organizer.UserID, &bookingID)
	if err != nil {
		return MyAd{}, Insights{}, err
	}
	if len(ads) == 0 {
		return MyAd{}, Insights{}, errBookingNotFound
	}
	insights, err := s.insights(ctx, ads[0].Ad)
	return ads[0], insights, err
}

func (s *Service) insights(ctx context.Context, ad Ad) (Insights, error) {
	out := Insights{Formats: []FormatResults{}, Days: []DayResults{}}
	formats, err := s.queries.AdFormatResults(ctx, ad.ID)
	if err != nil {
		return out, err
	}
	for _, f := range formats {
		spent := ad.BannerKobo
		if f.Format == FormatFeatured {
			spent = ad.AmountKobo - ad.BannerKobo
		}
		out.Formats = append(out.Formats, FormatResults{Format: f.Format, SpentKobo: spent, Results: Results{
			Views: f.Views, Clicks: f.Clicks, Visits: f.Visits, Purchases: f.Purchases, TicketsSold: f.TicketsSold, SalesKobo: f.SalesKobo}})
	}
	days, err := s.queries.AdDayResults(ctx, featureddb.AdDayResultsParams{BookingID: ad.ID, Today: today(s.now())})
	if err != nil {
		return out, err
	}
	for _, d := range days {
		// After its last day it can only still bring a sale: a quiet day then says nothing.
		if day := d.Day.Format(time.DateOnly); day <= ad.LastDay || d.Purchases > 0 {
			out.Days = append(out.Days, DayResults{Day: day, Views: d.Views, Clicks: d.Clicks, Visits: d.Visits, Purchases: d.Purchases})
		}
	}
	return out, nil
}

// ---- keeping them posted ----

const (
	// Nobody wants to hear about an ad at midnight.
	morningHour = 9
	// A run of a day or two is warned on its last day, once it has had time to show.
	afternoonHour = 15
)

// TellOrganizers says when an ad has started, when it's about to end, and how
// it went, each once.
func (s *Service) TellOrganizers(ctx context.Context) (int, error) {
	now := s.now()
	hour := now.In(lagos).Hour()
	if hour < morningHour {
		return 0, nil
	}
	told := 0
	for _, tell := range []func(context.Context, pgx.Tx, time.Time) (int, error){
		s.tellStarted,
		func(ctx context.Context, tx pgx.Tx, day time.Time) (int, error) {
			return s.tellEnding(ctx, tx, day, hour >= afternoonHour)
		},
		s.sendResults,
	} {
		n, err := s.inTx(ctx, func(tx pgx.Tx) (int, error) { return tell(ctx, tx, today(now)) })
		told += n
		if err != nil {
			return told, err
		}
	}
	return told, nil
}

func (s *Service) inTx(ctx context.Context, work func(pgx.Tx) (int, error)) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	n, err := work(tx)
	if err != nil {
		return 0, err
	}
	return n, tx.Commit(ctx)
}

func (s *Service) tellStarted(ctx context.Context, tx pgx.Tx, day time.Time) (int, error) {
	rows, err := s.queries.WithTx(tx).AdsStarted(ctx, day)
	if err != nil {
		return 0, err
	}
	told := 0
	for _, r := range rows {
		if !r.BookedAhead {
			continue
		}
		if err := s.tell(ctx, tx, r.OrganizerID, r.EventID, r.ID, "Your promotion is live",
			r.EventName+" is in front of people until "+r.LastDay.Format("Mon 2 Jan")+". See how it's doing any time."); err != nil {
			return 0, err
		}
		told++
	}
	return told, nil
}

func (s *Service) tellEnding(ctx context.Context, tx pgx.Tx, day time.Time, lastDays bool) (int, error) {
	rows, err := s.queries.WithTx(tx).AdsEnding(ctx, featureddb.AdsEndingParams{Today: day, LastDays: lastDays})
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		title := "Your promotion ends tomorrow"
		if r.EndsToday {
			title = "Your promotion ends tonight"
		}
		body := r.EventName + " has had its run. You'll get its results when it's over."
		if r.CanRenew {
			body = r.EventName + " is still on after that. Extend it to stay in front of people."
		}
		if err := s.tell(ctx, tx, r.OrganizerID, r.EventID, r.ID, title, body); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

// sendResults is the report an organizer gets when a run is over.
func (s *Service) sendResults(ctx context.Context, tx pgx.Tx, day time.Time) (int, error) {
	queries := s.queries.WithTx(tx)
	rows, err := queries.AdsOver(ctx, day)
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		ads, err := queries.MyAds(ctx, featureddb.MyAdsParams{OrganizerID: r.OrganizerID, BookingID: &r.ID})
		if err != nil {
			return 0, err
		}
		if len(ads) == 0 {
			continue
		}
		ad := ads[0]
		if err := s.tell(ctx, tx, r.OrganizerID, r.EventID, r.ID, "How your promotion did",
			fmt.Sprintf("%s: %s, %s and %s.", ad.EventName, counted(ad.Views, "impression"), counted(ad.Visits, "visit"), counted(ad.Purchases, "ticket purchase"))); err != nil {
			return 0, err
		}
		if s.team.Emails == nil || r.Email == "" {
			continue
		}
		b := ad.FeaturedBooking
		report := mail.AdResults(r.Email, mail.AdReport{
			Event: ad.EventName, Ran: ranFor(b.FirstDay, int(b.Days)), Spent: mail.Naira(b.AmountKobo - b.RefundKobo),
			Impressions: ad.Views, Clicks: ad.Clicks, Visits: ad.Visits, Purchases: ad.Purchases, Tickets: ad.TicketsSold, Sales: mail.Naira(ad.SalesKobo),
		})
		if err := s.team.Emails.EnqueueEmails(ctx, tx, []mail.Message{report}); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

func counted(n int64, what string) string {
	if n != 1 {
		what += "s"
	}
	return mail.Count(n) + " " + what
}

func ranFor(first time.Time, days int) string {
	if days == 1 {
		return first.Format("Mon 2 Jan")
	}
	return strings.Join([]string{first.Format("Mon 2 Jan"), first.AddDate(0, 0, days-1).Format("Mon 2 Jan")}, " to ")
}
