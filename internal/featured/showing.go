package featured

import (
	"context"
	"encoding/json"
	"time"

	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/featured/featureddb"
)

// RotateSeconds is how long a banner stays up before the next one.
const RotateSeconds = 10

// Banner is a promoted event at the top of Home.
type Banner struct {
	// AdID is what a view or a tap is counted against.
	AdID     string `json:"adId"`
	EventID  string `json:"eventId"`
	ImageURL string `json:"imageUrl"`
	// What's written under the picture.
	EventName string    `json:"eventName"`
	StartsAt  time.Time `json:"startsAt"`
	Timezone  string    `json:"timezone"`
	VenueName *string   `json:"venueName"`
	City      string    `json:"city"`
}

type Banners struct {
	Items         []Banner `json:"items"`
	RotateSeconds int      `json:"rotateSeconds"`
}

// Banners is today's, least seen first. One query.
func (s *Service) Banners(ctx context.Context, viewer auth.Principal) (Banners, error) {
	rows, err := s.queries.BannersToday(ctx, optionalID(viewer))
	if err != nil {
		return Banners{}, err
	}
	out := Banners{Items: make([]Banner, 0, len(rows)), RotateSeconds: RotateSeconds}
	for _, r := range rows {
		out.Items = append(out.Items, Banner{AdID: r.BookingID, EventID: r.EventID, ImageURL: r.BannerUrl, EventName: r.Name,
			StartsAt: r.StartsAt, Timezone: r.Timezone, VenueName: r.VenueName, City: r.City})
	}
	return out, nil
}

func optionalID(viewer auth.Principal) *string {
	if viewer.UserID == "" {
		return nil
	}
	return &viewer.UserID
}

// Seen is one ad's views and taps since the last report.
type Seen struct {
	AdID   string `json:"adId"`
	Format string `json:"format"`
	Views  int    `json:"views"`
	Clicks int    `json:"clicks"`
}

const (
	// A phone reports every few seconds, and can't have shown more than this
	// in between: anything bigger is someone inflating the numbers.
	maxSeenItems = 20
	maxSeenEach  = 5
)

// Count adds what someone saw. Ads that aren't showing today are ignored
// rather than refused: a phone can report one just after midnight.
func (s *Service) Count(ctx context.Context, viewer auth.Principal, seen []Seen) error {
	if len(seen) == 0 || len(seen) > maxSeenItems {
		return invalid("seen", "Send 1 to 20 at a time.")
	}
	type row struct {
		AdID   string `json:"ad_id"`
		Format string `json:"format"`
		Views  int    `json:"views"`
		Clicks int    `json:"clicks"`
	}
	rows := make([]row, 0, len(seen))
	for _, item := range seen {
		if !uuidLike.MatchString(item.AdID) || (item.Format != FormatFeatured && item.Format != FormatBanner) ||
			item.Views < 0 || item.Clicks < 0 || item.Views > maxSeenEach || item.Clicks > maxSeenEach {
			return invalid("seen", "That isn't something that could have been seen.")
		}
		rows = append(rows, row(item))
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if _, err = s.queries.CountAds(ctx, featureddb.CountAdsParams{Seen: encoded, ViewerID: optionalID(viewer)}); err != nil {
		return err
	}
	return nil
}

// Visit is someone reaching an event's page through its ad.
type Visit struct {
	AdID   string `json:"adId"`
	Format string `json:"format"`
	// VisitorID is made up by the phone or browser, and stays the same on it.
	VisitorID string `json:"visitorId"`
	// Arrived is false when they were already here and have just signed in:
	// that isn't another visit, but it says whose the last one was.
	Arrived bool `json:"arrived"`
}

// Visited counts it, once a person a day.
func (s *Service) Visited(ctx context.Context, viewer auth.Principal, v Visit) error {
	if !uuidLike.MatchString(v.AdID) || !uuidLike.MatchString(v.VisitorID) || (v.Format != FormatFeatured && v.Format != FormatBanner) {
		return invalid("adId", "That isn't a visit from an ad.")
	}
	if v.Arrived {
		if err := s.queries.AddVisit(ctx, featureddb.AddVisitParams{AdID: v.AdID, Format: v.Format, Visitor: v.VisitorID, ViewerID: optionalID(viewer)}); err != nil {
			return err
		}
	}
	if viewer.UserID == "" {
		return nil
	}
	return s.queries.ClaimVisits(ctx, featureddb.ClaimVisitsParams{ViewerID: viewer.UserID, Visitor: v.VisitorID})
}
