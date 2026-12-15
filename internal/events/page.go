package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/events/eventsdb"
)

// Page is everything the event screen shows, in one response. Ticket
// holdings, ratings, the feed and resale join it as their milestones land.
type Page struct {
	Event EventDetail `json:"event"`
	// Date is the date the page is about: the one asked for, else the next
	// (or current) one, else the last. Tiers show what's left for this date.
	Date *Date `json:"date"`
	// UpcomingDates lists up to 30 dates still to come, for the date picker.
	UpcomingDates []Date      `json:"upcomingDates"`
	Recurrence    *Recurrence `json:"recurrence"`
	Organizer     Person      `json:"organizer"`
	Venue         *Venue      `json:"venue"`
	Categories    []Category  `json:"categories"`
	Tiers         []Tier      `json:"tiers"`
	Viewer        Viewer      `json:"viewer"`
	// AddOns are the extras on sale, with what's left of each for the page's date.
	AddOns []AddOn `json:"addOns"`
	// PublicPromos are codes the organizer shows to everyone.
	PublicPromos []PublicPromo `json:"publicPromos"`
	Ratings      Ratings       `json:"ratings"`
	// Manage is only sent to the organizer.
	Manage *Manage `json:"manage,omitempty"`
}

type EventDetail struct {
	ID                 string     `json:"id"`
	Status             string     `json:"status"`
	Name               string     `json:"name"`
	Description        string     `json:"description"`
	ImageURL           string     `json:"imageUrl"`
	Address            string     `json:"address"`
	City               string     `json:"city"`
	Country            string     `json:"country"`
	Latitude           float64    `json:"latitude"`
	Longitude          float64    `json:"longitude"`
	GeofenceRadiusM    int32      `json:"geofenceRadiusM"`
	StartsAt           time.Time  `json:"startsAt"`
	EndsAt             time.Time  `json:"endsAt"`
	Timezone           string     `json:"timezone"`
	Currency           string     `json:"currency"`
	IsPaid             bool       `json:"isPaid"`
	PriceFromKobo      int64      `json:"priceFromKobo"`
	FeeMode            string     `json:"feeMode"`
	SavedCount         int32      `json:"savedCount"`
	CancelledAt        *time.Time `json:"cancelledAt"`
	CancellationReason string     `json:"cancellationReason,omitempty"`
	// DoorOpensMinutes is how long before each date starts its door opens
	// and its tickets start working.
	DoorOpensMinutes int32 `json:"doorOpensMinutes"`
	// Resale is whether ticket holders can resell and on what terms.
	Resale ResaleTerms `json:"resale"`
	// SeriesEndsAt is when the last date ends; the same as endsAt for a one-off.
	SeriesEndsAt time.Time `json:"seriesEndsAt"`
	// Phase is "upcoming", "live" or "ended" for the page's date, worked out on the server.
	Phase string `json:"phase"`
}

// Date is one date of an event. A ticket is for one date, and only works at
// the door from TicketsValidFrom until TicketsValidUntil.
type Date struct {
	ID                string    `json:"id"`
	StartsAt          time.Time `json:"startsAt"`
	EndsAt            time.Time `json:"endsAt"`
	Status            string    `json:"status,omitempty"`
	TicketsValidFrom  time.Time `json:"ticketsValidFrom"`
	TicketsValidUntil time.Time `json:"ticketsValidUntil"`
}

// Recurrence describes a series, for display and for the edit screen.
type Recurrence struct {
	Kind        string  `json:"kind"`
	Interval    int     `json:"interval"`
	Days        []int   `json:"days,omitempty"`
	DayOfMonth  int     `json:"dayOfMonth,omitempty"`
	WeekOfMonth int     `json:"weekOfMonth,omitempty"`
	Weekday     *int    `json:"weekday,omitempty"`
	Until       *string `json:"until"`
}

type rawDate struct {
	ID       string    `json:"id"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
	Status   string    `json:"status"`
}

type ResaleTerms struct {
	Enabled        bool  `json:"enabled"`
	AllowBids      bool  `json:"allowBids"`
	MaxMarkupPct   int32 `json:"maxMarkupPct"`
	BidWindowHours int32 `json:"bidWindowHours"`
}

func presentDate(d rawDate, doorOpens time.Duration) Date {
	from, until := TicketValidity(Window{StartsAt: d.StartsAt, EndsAt: d.EndsAt}, doorOpens)
	return Date{ID: d.ID, StartsAt: d.StartsAt, EndsAt: d.EndsAt, Status: d.Status, TicketsValidFrom: from, TicketsValidUntil: until}
}

type Person struct {
	ID        string  `json:"id"`
	FullName  string  `json:"fullName"`
	Handle    *string `json:"handle"`
	AvatarURL string  `json:"avatarUrl"`
}

type Venue struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Verified bool   `json:"verified"`
}

// Tier is a kind of ticket and whether it can be bought right now.
type Tier struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	Description    string     `json:"description"`
	PriceKobo      int64      `json:"priceKobo"`
	Remaining      int32      `json:"remaining"`
	AvailableFrom  *time.Time `json:"availableFrom"`
	AvailableUntil *time.Time `json:"availableUntil"`
	// Presale is an early tier on its own window, before main sales open.
	Presale bool `json:"presale"`
	// State is "on_sale", "not_yet", "sale_ended", "sold_out" or "closed"
	// (the event has ended or was cancelled).
	State string `json:"state"`
	// Quantity and Sold are only sent to the organizer.
	Quantity *int32 `json:"quantity,omitempty"`
	Sold     *int32 `json:"sold,omitempty"`
}

type Viewer struct {
	SignedIn bool `json:"signedIn"`
	// Role is "organizer", "staff" or "guest".
	Role  string `json:"role"`
	Saved bool   `json:"saved"`
	// Reminder is the viewer's reminder times; the defaults until they change them.
	Reminder *Reminder `json:"reminder,omitempty"`
	// MyRating is what the viewer said, if they rated it.
	MyRating *Review `json:"myRating"`
	// TicketCount is how many tickets the viewer holds for the page's date.
	TicketCount int32 `json:"ticketCount"`
	// OnWaitlist is true when the viewer is waiting for seats on the page's date.
	OnWaitlist bool `json:"onWaitlist"`
	// FriendsGoing is the people the viewer follows who hold a ticket for the
	// page's date and share where they go: all of them counted, up to 50 listed.
	FriendsGoing FriendsGoing `json:"friendsGoing"`
}

type FriendsGoing struct {
	Count  int      `json:"count"`
	People []Person `json:"people"`
}

type AddOn struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	PriceKobo    int64          `json:"priceKobo"`
	Redemption   string         `json:"redemption"`
	Location     string         `json:"location"`
	MaxPerTicket int            `json:"maxPerTicket"`
	Variants     []AddOnVariant `json:"variants"`
}

type AddOnVariant struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Remaining int    `json:"remaining"`
}

type PublicPromo struct {
	Code          string     `json:"code"`
	DiscountType  string     `json:"discountType"`
	DiscountValue int64      `json:"discountValue"`
	AppliesTo     string     `json:"appliesTo"`
	EndsAt        *time.Time `json:"endsAt"`
}

// Ratings is the stars and the latest few things people wrote.
type Ratings struct {
	Average float64  `json:"average"`
	Count   int32    `json:"count"`
	Recent  []Review `json:"recent"`
}

type Manage struct {
	PlatformFeeBps int32 `json:"platformFeeBps"`
	// PlatformFeeFlatKobo is the fixed part of Vera's fee on each ticket.
	PlatformFeeFlatKobo int64      `json:"platformFeeFlatKobo"`
	Capacity            int32      `json:"capacity"`
	PublishedAt         *time.Time `json:"publishedAt"`
}

type storedTier struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	Description    string     `json:"description"`
	PriceKobo      int64      `json:"priceKobo"`
	Quantity       int32      `json:"quantity"`
	Sold           int32      `json:"sold"`
	Held           int32      `json:"held"`
	AvailableFrom  *time.Time `json:"availableFrom"`
	AvailableUntil *time.Time `json:"availableUntil"`
	Presale        bool       `json:"presale"`
}

func phaseOf(now, startsAt, endsAt time.Time) string {
	switch {
	case now.Before(startsAt):
		return "upcoming"
	case now.Before(endsAt):
		return "live"
	default:
		return "ended"
	}
}

func tierState(now time.Time, status string, date *rawDate, tier storedTier) string {
	switch {
	case status != "published" || date == nil || date.Status != "scheduled" || !now.Before(date.EndsAt):
		return "closed"
	case tier.Sold+tier.Held >= tier.Quantity:
		return "sold_out"
	case tier.AvailableFrom != nil && now.Before(*tier.AvailableFrom):
		return "not_yet"
	case tier.AvailableUntil != nil && !now.Before(*tier.AvailableUntil):
		return "sale_ended"
	default:
		return "on_sale"
	}
}

var errDateNotFound = apierr.New(404, "DATE_NOT_FOUND", "That date isn't part of this event.")

// Page loads an event for a viewer, who may be signed out (viewerID ""),
// about one of its dates (dateID "" for the next one). A draft only exists
// for its organizer and staff.
func (s *Service) Page(ctx context.Context, viewerID, eventID, dateID string) (Page, error) {
	params := eventsdb.GetEventPageParams{ID: eventID}
	if viewerID != "" {
		params.ViewerID = &viewerID
	}
	if dateID != "" {
		params.DateID = &dateID
	}
	row, err := s.queries.GetEventPage(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return Page{}, errNotFound
	}
	if err != nil {
		return Page{}, err
	}

	role := "guest"
	switch {
	case viewerID != "" && row.OrganizerID == viewerID:
		role = "organizer"
	case row.IsStaff:
		role = "staff"
	}
	// A draft is the host's alone; door staff see the event once it's published.
	if row.Status == "draft" && role != "organizer" {
		return Page{}, errNotFound
	}

	var stored []storedTier
	if err := json.Unmarshal(row.Tiers, &stored); err != nil {
		return Page{}, fmt.Errorf("events: reading tiers: %w", err)
	}
	var categories []Category
	if err := json.Unmarshal(row.Categories, &categories); err != nil {
		return Page{}, fmt.Errorf("events: reading categories: %w", err)
	}
	var chosen *rawDate
	if len(row.Date) > 0 && string(row.Date) != "null" {
		chosen = &rawDate{}
		if err := json.Unmarshal(row.Date, chosen); err != nil {
			return Page{}, fmt.Errorf("events: reading date: %w", err)
		}
	}
	if dateID != "" && (chosen == nil || chosen.ID != dateID) {
		return Page{}, errDateNotFound
	}
	var upcoming []rawDate
	if err := json.Unmarshal(row.UpcomingDates, &upcoming); err != nil {
		return Page{}, fmt.Errorf("events: reading dates: %w", err)
	}

	now := s.now()
	page := Page{
		Event: EventDetail{
			ID: row.ID, Status: row.Status, Name: row.Name, Description: row.Description, ImageURL: row.ImageUrl,
			Address: row.Address, City: row.City, Country: row.Country, Latitude: row.Latitude, Longitude: row.Longitude,
			GeofenceRadiusM: row.GeofenceRadiusM, StartsAt: row.StartsAt, EndsAt: row.EndsAt, Timezone: row.Timezone,
			Currency: row.Currency, IsPaid: row.IsPaid, PriceFromKobo: row.PriceFromKobo, FeeMode: row.FeeMode,
			SavedCount: row.SavedCount, CancelledAt: row.CancelledAt, CancellationReason: row.CancellationReason,
			SeriesEndsAt: row.SeriesEndsAt, DoorOpensMinutes: row.DoorOpensMinutes,
			Resale: ResaleTerms{Enabled: row.ResaleEnabled, AllowBids: row.ResaleAllowBids, MaxMarkupPct: row.ResaleMaxMarkupPct, BidWindowHours: row.ResaleBidWindowHours}, Phase: phaseOf(now, row.StartsAt, row.EndsAt),
		},
		UpcomingDates: make([]Date, 0, len(upcoming)),
		Organizer:     Person{ID: row.OrganizerID, FullName: row.OrganizerName, Handle: row.OrganizerHandle, AvatarURL: row.OrganizerAvatarUrl},
		Categories:    categories,
		Tiers:         make([]Tier, 0, len(stored)),
		Viewer:        Viewer{SignedIn: viewerID != "", Role: role, Saved: row.Saved},
	}
	if chosen != nil {
		date := presentDate(*chosen, Minutes(row.DoorOpensMinutes))
		page.Date = &date
		page.Event.Phase = phaseOf(now, chosen.StartsAt, chosen.EndsAt)
	}
	for _, d := range upcoming {
		page.UpcomingDates = append(page.UpcomingDates, presentDate(d, Minutes(row.DoorOpensMinutes)))
	}
	if row.Recurrence != "none" {
		rule := ruleFromStored(row.Recurrence, row.RecurrenceInterval, row.RecurrenceDays,
			row.RecurrenceDayOfMonth, row.RecurrenceWeekOfMonth, row.RecurrenceWeekday, row.RecurrenceUntil)
		recurrence := &Recurrence{Kind: rule.Kind, Interval: rule.Interval, Days: rule.Days, DayOfMonth: rule.DayOfMonth, WeekOfMonth: rule.WeekOfMonth}
		if rule.Kind == "monthly_weekday" {
			recurrence.Weekday = &rule.Weekday
		}
		if rule.Until != nil {
			until := rule.Until.Format(time.DateOnly)
			recurrence.Until = &until
		}
		page.Recurrence = recurrence
	}
	page.Viewer.TicketCount = row.MyTicketCount
	page.Viewer.OnWaitlist = row.OnWaitlist
	page.Viewer.FriendsGoing = FriendsGoing{People: []Person{}}
	if len(row.FriendsGoing) > 0 {
		if err := json.Unmarshal(row.FriendsGoing, &page.Viewer.FriendsGoing); err != nil {
			return Page{}, fmt.Errorf("events: reading friends going: %w", err)
		}
	}
	if err := json.Unmarshal(row.AddOns, &page.AddOns); err != nil {
		return Page{}, fmt.Errorf("events: reading add-ons: %w", err)
	}
	if err := json.Unmarshal(row.PublicPromos, &page.PublicPromos); err != nil {
		return Page{}, fmt.Errorf("events: reading promo codes: %w", err)
	}
	page.Ratings = Ratings{Count: row.RatingCount, Recent: []Review{}}
	if row.RatingCount > 0 {
		page.Ratings.Average = math.Round(float64(row.RatingTotal)/float64(row.RatingCount)*10) / 10
	}
	if err := json.Unmarshal(row.RecentReviews, &page.Ratings.Recent); err != nil {
		return Page{}, fmt.Errorf("events: reading reviews: %w", err)
	}
	if len(row.MyRating) > 0 && string(row.MyRating) != "null" {
		page.Viewer.MyRating = &Review{}
		if err := json.Unmarshal(row.MyRating, page.Viewer.MyRating); err != nil {
			return Page{}, fmt.Errorf("events: reading rating: %w", err)
		}
	}
	if viewerID != "" {
		reminder := defaultReminder
		if len(row.Reminder) > 0 && string(row.Reminder) != "null" {
			if err := json.Unmarshal(row.Reminder, &reminder); err != nil {
				return Page{}, fmt.Errorf("events: reading reminder: %w", err)
			}
		}
		page.Viewer.Reminder = &reminder
	}
	if row.VenueID != nil && row.VenueName != nil {
		page.Venue = &Venue{ID: *row.VenueID, Name: *row.VenueName, Verified: row.VenueVerified != nil && *row.VenueVerified}
	}
	for _, tier := range stored {
		presented := Tier{
			ID: tier.ID, Name: tier.Name, Description: tier.Description, PriceKobo: tier.PriceKobo,
			Remaining: max(tier.Quantity-tier.Sold-tier.Held, 0), AvailableFrom: tier.AvailableFrom, AvailableUntil: tier.AvailableUntil, Presale: tier.Presale,
			State: tierState(now, row.Status, chosen, tier),
		}
		if role == "organizer" {
			presented.Quantity, presented.Sold = &tier.Quantity, &tier.Sold
		}
		page.Tiers = append(page.Tiers, presented)
	}
	if role == "organizer" {
		page.Manage = &Manage{PlatformFeeBps: row.PlatformFeeBps, PlatformFeeFlatKobo: row.PlatformFeeFlatKobo, Capacity: row.Capacity, PublishedAt: row.PublishedAt}
	}
	return page, nil
}
