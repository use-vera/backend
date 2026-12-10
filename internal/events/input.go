package events

import (
	"net/url"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // event time zones must resolve even in a bare container
	"unicode/utf8"

	"github.com/use-vera/backend/internal/apierr"
)

// Limits on what an event can say about itself.
const (
	maxTiers          = 12
	maxCategories     = 10
	maxCapacity       = 200000
	maxTicketKobo     = 1_000_000_000 // ₦10,000,000 a ticket
	maxEventLength    = 31 * 24 * time.Hour
	defaultGeofenceM  = 150
	minGeofenceM      = 20
	maxGeofenceM      = 10000
	defaultTimezone   = "Africa/Lagos"
	maxDescriptionLen = 1200
)

var (
	categorySlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	uuidLike     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

// EventInput is the body of create and edit. On create, the required fields
// must be present; on edit, anything left out keeps its value.
type EventInput struct {
	Name            *string    `json:"name"`
	Description     *string    `json:"description"`
	ImageURL        *string    `json:"imageUrl"`
	VenueName       *string    `json:"venueName"`
	Address         *string    `json:"address"`
	City            *string    `json:"city"`
	Latitude        *float64   `json:"latitude"`
	Longitude       *float64   `json:"longitude"`
	GeofenceRadiusM *int32     `json:"geofenceRadiusM"`
	StartsAt        *time.Time `json:"startsAt"`
	EndsAt          *time.Time `json:"endsAt"`
	Timezone        *string    `json:"timezone"`
	// Recurrence makes the event a series. Left out on create, it's a one-off.
	Recurrence *RecurrenceInput `json:"recurrence"`
	FeeMode    *string          `json:"feeMode"`
	// DoorOpensMinutes is how long before each date starts the door opens
	// and tickets start working: 0 to 1440, two hours if left out.
	DoorOpensMinutes *int32 `json:"doorOpensMinutes"`
	// Resale is how ticket holders may resell; left out, resale and offers
	// are on with a 25% cap and a 12-hour window to pay for an accepted offer.
	Resale     *ResaleSettings `json:"resale"`
	Categories *[]string       `json:"categories"`
	Tiers      *[]TierInput    `json:"tiers"`
	// Publish puts a new event live straight away instead of saving a draft.
	Publish bool `json:"publish"`
}

type TierInput struct {
	// ID is set for a tier that already exists; leave it out to add one.
	ID             *string    `json:"id"`
	Name           string     `json:"name"`
	Description    string     `json:"description"`
	PriceKobo      int64      `json:"priceKobo"`
	Quantity       int32      `json:"quantity"`
	AvailableFrom  *time.Time `json:"availableFrom"`
	AvailableUntil *time.Time `json:"availableUntil"`
	// Presale tiers sell early, on their own window (availableFrom and
	// availableUntil both required), which ends before main sales open.
	Presale bool `json:"presale"`
}

func text(field string, raw *string, minLength, maxLength int) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	value := strings.TrimSpace(*raw)
	length := utf8.RuneCountInString(value)
	if length < minLength {
		return nil, invalid(field, "This can't be empty.")
	}
	if length > maxLength {
		return nil, invalid(field, "That's too long.")
	}
	if strings.ContainsRune(value, 0) {
		return nil, invalid(field, "That contains a character we can't store.")
	}
	return &value, nil
}

// Posters must live on Vera's image host, like profile pictures: any other
// URL would point every viewer's app at a server someone else controls.
// imageCloud is Vera's Cloudinary account. Set once at start-up; empty
// (local development without Cloudinary) allows any Cloudinary picture.
var imageCloud string

// SetImageCloud names Vera's Cloudinary account, so pictures from anyone
// else's (which they could swap after review) are refused. Call it once at
// start-up.
func SetImageCloud(name string) { imageCloud = name }

// IsVeraImage allows only pictures stored in Vera's own Cloudinary account.
func IsVeraImage(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "res.cloudinary.com" || len(raw) > 600 {
		return false
	}
	return imageCloud == "" || strings.HasPrefix(parsed.Path, "/"+imageCloud+"/")
}

func cleanImageURL(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	value := strings.TrimSpace(*raw)
	if value == "" {
		return &value, nil
	}
	if !IsVeraImage(value) {
		return nil, invalid("imageUrl", "That picture isn't hosted by Vera.")
	}
	return &value, nil
}

// clean validates and normalizes the fields present. create says whether the
// required ones must be there.
// ResaleSettings is the organizer's say over reselling their tickets.
type ResaleSettings struct {
	Enabled   *bool `json:"enabled"`
	AllowBids *bool `json:"allowBids"`
	// MaxMarkupPct caps a resale price above what the seller paid (0-100).
	MaxMarkupPct *int32 `json:"maxMarkupPct"`
	// BidWindowHours is how long a bidder has to pay once accepted (1-72).
	BidWindowHours *int32 `json:"bidWindowHours"`
}

func (in EventInput) clean(create bool) (EventInput, error) {
	var out EventInput
	var err error
	out.Publish = in.Publish

	if out.Name, err = text("name", in.Name, 2, 140); err != nil {
		return out, err
	}
	if out.Description, err = text("description", in.Description, 0, maxDescriptionLen); err != nil {
		return out, err
	}
	if out.ImageURL, err = cleanImageURL(in.ImageURL); err != nil {
		return out, err
	}
	if out.VenueName, err = text("venueName", in.VenueName, 0, 300); err != nil {
		return out, err
	}
	if out.Address, err = text("address", in.Address, 2, 300); err != nil {
		return out, err
	}
	if out.City, err = text("city", in.City, 0, 80); err != nil {
		return out, err
	}

	if (in.Latitude == nil) != (in.Longitude == nil) {
		return out, invalid("latitude", "Send the latitude and longitude together.")
	}
	if in.Latitude != nil {
		if *in.Latitude < -90 || *in.Latitude > 90 || *in.Longitude < -180 || *in.Longitude > 180 {
			return out, invalid("latitude", "That location isn't on the map.")
		}
		if *in.Latitude == 0 && *in.Longitude == 0 {
			return out, invalid("latitude", "Pick where the event is.")
		}
		out.Latitude, out.Longitude = in.Latitude, in.Longitude
	}

	if in.GeofenceRadiusM != nil {
		if *in.GeofenceRadiusM < minGeofenceM || *in.GeofenceRadiusM > maxGeofenceM {
			return out, invalid("geofenceRadiusM", "The check-in radius is 20 m to 10 km.")
		}
		out.GeofenceRadiusM = in.GeofenceRadiusM
	}

	if in.Timezone != nil {
		zone := strings.TrimSpace(*in.Timezone)
		if _, err := time.LoadLocation(zone); err != nil || zone == "" || zone == "Local" {
			return out, invalid("timezone", "That time zone isn't one we know.")
		}
		out.Timezone = &zone
	}

	if in.FeeMode != nil {
		switch *in.FeeMode {
		case "absorbed", "passed_on":
			out.FeeMode = in.FeeMode
		default:
			return out, invalid("feeMode", "Pick absorbed or passed_on.")
		}
	}

	if in.StartsAt != nil {
		at := in.StartsAt.UTC().Truncate(time.Second)
		out.StartsAt = &at
	}
	if in.EndsAt != nil {
		at := in.EndsAt.UTC().Truncate(time.Second)
		out.EndsAt = &at
	}

	if in.DoorOpensMinutes != nil {
		if *in.DoorOpensMinutes < 0 || *in.DoorOpensMinutes > 1440 {
			return out, invalid("doorOpensMinutes", "Doors can open up to 24 hours (1440 minutes) before the start.")
		}
		out.DoorOpensMinutes = in.DoorOpensMinutes
	}

	if in.Resale != nil {
		r := *in.Resale
		if r.MaxMarkupPct != nil && (*r.MaxMarkupPct < 0 || *r.MaxMarkupPct > 100) {
			return out, invalid("resale.maxMarkupPct", "Allow between 0% and 100% above the price paid.")
		}
		if r.BidWindowHours != nil && (*r.BidWindowHours < 1 || *r.BidWindowHours > 72) {
			return out, invalid("resale.bidWindowHours", "Give buyers 1 to 72 hours to pay for an accepted offer.")
		}
		out.Resale = &r
	}

	if in.Categories != nil {
		picked := *in.Categories
		if len(picked) > maxCategories {
			return out, invalid("categories", "Pick up to 10 categories.")
		}
		seen := map[string]bool{}
		slugs := make([]string, 0, len(picked))
		for _, slug := range picked {
			if !categorySlug.MatchString(slug) {
				return out, invalid("categories", "That category doesn't exist.")
			}
			if !seen[slug] {
				seen[slug] = true
				slugs = append(slugs, slug)
			}
		}
		out.Categories = &slugs
	}

	if in.Tiers != nil {
		tiers, err := cleanTiers(*in.Tiers)
		if err != nil {
			return out, err
		}
		// Presale is over before the event starts (when the start is known here).
		if out.StartsAt != nil {
			for _, tier := range tiers {
				if tier.Presale && tier.AvailableUntil.After(*out.StartsAt) {
					return out, invalid("tiers.availableUntil", "The presale has to end before the event starts.")
				}
			}
		}
		out.Tiers = &tiers
	}
	out.Recurrence = in.Recurrence

	if create {
		switch {
		case out.Name == nil:
			return out, invalid("name", "Give the event a name.")
		case out.Address == nil:
			return out, invalid("address", "Say where the event is.")
		case out.Latitude == nil:
			return out, invalid("latitude", "Pick where the event is on the map.")
		case out.StartsAt == nil:
			return out, invalid("startsAt", "Say when the event starts.")
		case out.EndsAt == nil:
			return out, invalid("endsAt", "Say when the event ends.")
		case out.Tiers == nil || len(*out.Tiers) == 0:
			return out, invalid("tiers", "Add at least one kind of ticket.")
		}
	}
	return out, nil
}

func cleanTiers(raw []TierInput) ([]TierInput, error) {
	if len(raw) == 0 {
		return nil, invalid("tiers", "Add at least one kind of ticket.")
	}
	if len(raw) > maxTiers {
		return nil, invalid("tiers", "Up to 12 kinds of ticket.")
	}
	names := map[string]bool{}
	ids := map[string]bool{}
	var total int64
	tiers := make([]TierInput, 0, len(raw))
	for _, tier := range raw {
		name, err := text("tiers.name", &tier.Name, 1, 60)
		if err != nil {
			return nil, err
		}
		description, err := text("tiers.description", &tier.Description, 0, 180)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(*name)
		if names[key] {
			return nil, invalid("tiers.name", "Each kind of ticket needs its own name.")
		}
		names[key] = true

		if tier.ID != nil {
			id := strings.ToLower(*tier.ID)
			if !uuidLike.MatchString(id) || ids[id] {
				return nil, invalid("tiers.id", "That ticket type doesn't belong to this event.")
			}
			ids[id] = true
			tier.ID = &id
		}
		if tier.PriceKobo < 0 || tier.PriceKobo > maxTicketKobo {
			return nil, invalid("tiers.priceKobo", "A ticket can cost up to ₦10,000,000.")
		}
		// Whole naira, as the first backend priced tickets and the apps ask for them.
		if tier.PriceKobo%100 != 0 {
			return nil, invalid("tiers.priceKobo", "Prices are in whole naira.")
		}
		if tier.Quantity < 1 || tier.Quantity > maxCapacity {
			return nil, invalid("tiers.quantity", "Each kind of ticket needs between 1 and 200,000.")
		}
		total += int64(tier.Quantity)
		if tier.AvailableFrom != nil && tier.AvailableUntil != nil && !tier.AvailableUntil.After(*tier.AvailableFrom) {
			return nil, invalid("tiers.availableUntil", "A ticket's sale has to end after it starts.")
		}
		tier.Name, tier.Description = *name, *description
		tiers = append(tiers, tier)
	}
	if total > maxCapacity {
		return nil, invalid("tiers.quantity", "An event can have up to 200,000 tickets.")
	}

	// Presale comes first: its window is set, and every main tier that has an
	// opening time opens after the last presale closes.
	var presaleEnds *time.Time
	mainTiers := 0
	for _, tier := range tiers {
		if !tier.Presale {
			mainTiers++
			continue
		}
		if tier.AvailableFrom == nil || tier.AvailableUntil == nil {
			return nil, invalid("tiers.availableFrom", "A presale needs a start and an end.")
		}
		if presaleEnds == nil || tier.AvailableUntil.After(*presaleEnds) {
			presaleEnds = tier.AvailableUntil
		}
	}
	if presaleEnds != nil {
		if mainTiers == 0 {
			return nil, invalid("tiers", "Add a main ticket alongside the presale.")
		}
		for _, tier := range tiers {
			if !tier.Presale && tier.AvailableFrom != nil && tier.AvailableFrom.Before(*presaleEnds) {
				return nil, invalid("tiers.availableFrom", "Main sales have to open after the presale ends.")
			}
		}
	}

	// An event is free or paid, as in the first backend: a free tier on a paid
	// event would be a way round the fee.
	paid := tiers[0].PriceKobo > 0
	for _, tier := range tiers[1:] {
		if (tier.PriceKobo > 0) != paid {
			return nil, invalid("tiers.priceKobo", "Make every ticket free, or give every ticket a price.")
		}
	}
	return tiers, nil
}

// checkTimes applies the rules that need both ends of the event.
func checkTimes(startsAt, endsAt time.Time) error {
	if !endsAt.After(startsAt) {
		return invalid("endsAt", "The event has to end after it starts.")
	}
	if endsAt.Sub(startsAt) > maxEventLength {
		return invalid("endsAt", "An event can run for up to 31 days. Use a repeating event for a series.")
	}
	return nil
}

// tierTotals are the figures kept on the event so cards never read tiers.
type tierTotals struct {
	isPaid    bool
	priceFrom int64
	capacity  int32
}

func totalsOf(prices []int64, quantities []int32) tierTotals {
	var totals tierTotals
	for i, price := range prices {
		if price > 0 {
			totals.isPaid = true
		}
		if i == 0 || price < totals.priceFrom {
			totals.priceFrom = price
		}
		totals.capacity += quantities[i]
	}
	return totals
}

// normalizeVenueName is how two spellings of one place are matched.
func normalizeVenueName(name string) string {
	return strings.Join(strings.Fields(strings.ToLower(name)), " ")
}
