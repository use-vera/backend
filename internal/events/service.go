// Package events is creating and running events: categories, venues,
// tickets on offer, door staff, the event page and saved events.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/use-vera/backend/internal/notify"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
	"github.com/use-vera/backend/internal/events/eventsdb"
	"github.com/use-vera/backend/internal/geo"
	"github.com/use-vera/backend/internal/identity"
)

const maxStaff = 50

var (
	errNotFound  = apierr.New(404, "EVENT_NOT_FOUND", "We couldn't find that event.")
	errNotHost   = apierr.Forbidden("Only the event's organizer can do that.")
	errCancelled = apierr.Conflict("EVENT_CANCELLED", "This event was cancelled and can't be changed.")
)

type Service struct {
	pool            *pgxpool.Pool
	queries         *eventsdb.Queries
	platformFeeBps  int32
	platformFeeFlat int64
	attendance      Attendance
	notifier        Notifier
	now             func() time.Time
}

// Fees is Vera's cut of each ticket: a percentage (basis points) plus a
// fixed amount. New events take the current values and keep them.
type Fees struct {
	Bps      int
	FlatKobo int64
}

func NewService(pool *pgxpool.Pool, fees Fees) *Service {
	return &Service{
		pool: pool, queries: eventsdb.New(pool),
		platformFeeBps:  int32(fees.Bps), // #nosec G115 -- config bounds it to 0..3000
		platformFeeFlat: fees.FlatKobo,
		attendance:      noAttendance,
		now:             time.Now,
	}
}

// ---- categories ----

type Category struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	IconKey     string `json:"iconKey"`
	Description string `json:"description,omitempty"`
}

// VenueSuggestion is a place hosts have used before.
type VenueSuggestion struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Latitude   float64 `json:"latitude"`
	Longitude  float64 `json:"longitude"`
	Verified   bool    `json:"verified"`
	EventsHeld int32   `json:"eventsHeld"`
}

// SuggestVenues finds known venues matching what a host is typing, verified
// first, then nearest (lat and lng are optional). One query.
func (s *Service) SuggestVenues(ctx context.Context, query string, lat, lng *float64) ([]VenueSuggestion, error) {
	term := normalizeVenueName(query)
	if len([]rune(term)) < 2 || len([]rune(term)) > 100 {
		return []VenueSuggestion{}, nil
	}
	escaped := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(term)
	rows, err := s.queries.SuggestVenues(ctx, eventsdb.SuggestVenuesParams{Pattern: "%" + escaped + "%", Term: term, Lat: lat, Lng: lng})
	if err != nil {
		return nil, err
	}
	out := make([]VenueSuggestion, 0, len(rows))
	for _, row := range rows {
		out = append(out, VenueSuggestion{ID: row.ID, Name: row.Name, Latitude: row.Latitude, Longitude: row.Longitude, Verified: row.Verified, EventsHeld: row.EventsHeld})
	}
	return out, nil
}

func (s *Service) Categories(ctx context.Context) ([]Category, error) {
	rows, err := s.queries.ListCategories(ctx)
	if err != nil {
		return nil, err
	}
	categories := make([]Category, 0, len(rows))
	for _, row := range rows {
		categories = append(categories, Category{Slug: row.Slug, Name: row.Name, IconKey: row.IconKey, Description: row.Description})
	}
	return categories, nil
}

// ---- creating and editing ----

// tierRow is a tier as SyncParts reads it.
type tierRow struct {
	ID             *string    `json:"id"`
	Name           string     `json:"name"`
	Description    string     `json:"description"`
	PriceKobo      int64      `json:"price_kobo"`
	Quantity       int32      `json:"quantity"`
	AvailableFrom  *time.Time `json:"available_from"`
	AvailableUntil *time.Time `json:"available_until"`
	SortOrder      int        `json:"sort_order"`
	Presale        bool       `json:"presale"`
}

func tierRows(tiers []TierInput) ([]byte, tierTotals) {
	rows := make([]tierRow, len(tiers))
	prices := make([]int64, len(tiers))
	quantities := make([]int32, len(tiers))
	for i, tier := range tiers {
		rows[i] = tierRow{
			ID: tier.ID, Name: tier.Name, Description: tier.Description, PriceKobo: tier.PriceKobo,
			Quantity: tier.Quantity, AvailableFrom: tier.AvailableFrom, AvailableUntil: tier.AvailableUntil, SortOrder: i,
			Presale: tier.Presale,
		}
		prices[i], quantities[i] = tier.PriceKobo, tier.Quantity
	}
	encoded, _ := json.Marshal(rows) // plain structs; can't fail
	return encoded, totalsOf(prices, quantities)
}

// syncCategories sets the event's categories and refuses names that aren't
// active categories.
func syncCategories(ctx context.Context, queries *eventsdb.Queries, eventID string, slugs []string) error {
	matched, err := queries.SyncCategories(ctx, eventsdb.SyncCategoriesParams{EventID: eventID, Slugs: slugs})
	if err != nil {
		return err
	}
	if int(matched) != len(slugs) {
		return invalid("categories", "That category doesn't exist.")
	}
	return nil
}

func (s *Service) venueFor(ctx context.Context, queries *eventsdb.Queries, name *string, latitude, longitude float64) (*string, error) {
	if name == nil || *name == "" {
		return nil, nil
	}
	id, err := queries.FindOrCreateVenue(ctx, eventsdb.FindOrCreateVenueParams{
		Name: *name, NormalizedName: normalizeVenueName(*name), Latitude: latitude, Longitude: longitude,
	})
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// mapWriteError turns constraint failures the input checks can't fully
// rule out into answers a person can act on.
func mapWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "ticket_tiers_name_unique" {
		return invalid("tiers.name", "Each kind of ticket needs its own name.")
	}
	return err
}

// Create saves a new event as a draft, or publishes it at once. Its dates
// are worked out and stored with it: one for a one-off, one per date for a
// series (a year ahead; a daily job keeps open series topped up).
func (s *Service) Create(ctx context.Context, organizer auth.Principal, raw EventInput) (string, error) {
	in, err := raw.clean(true)
	if err != nil {
		return "", err
	}
	for _, tier := range *in.Tiers {
		if tier.ID != nil {
			return "", invalid("tiers.id", "A new event's tickets can't have ids yet.")
		}
	}
	now := s.now()
	sc, err := buildSchedule(*in.StartsAt, *in.EndsAt, valueOr(in.Timezone, defaultTimezone), in.Recurrence, nil)
	if err != nil {
		return "", err
	}
	dates, err := sc.dates(now)
	if err != nil {
		return "", err
	}
	seriesEnds := dates[len(dates)-1].EndsAt
	status := "draft"
	if in.Publish {
		if !seriesEnds.After(now) {
			return "", apierr.BadRequest("EVENT_IN_PAST", "This event has already ended, so it can't go live.")
		}
		status = "published"
	}
	tiers, totals := tierRows(*in.Tiers)
	rule := toStored(sc.rule)
	var through *time.Time
	if sc.recurring() {
		horizon := horizonFor(sc.startsAt, now)
		through = &horizon
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	venueID, err := s.venueFor(ctx, queries, in.VenueName, *in.Latitude, *in.Longitude)
	if err != nil {
		return "", err
	}
	var resale ResaleSettings
	if in.Resale != nil {
		resale = *in.Resale
	}
	eventID, err := queries.CreateEvent(ctx, eventsdb.CreateEventParams{
		OrganizerID: organizer.UserID, VenueID: venueID, Status: status, Name: *in.Name,
		Description: valueOr(in.Description, ""), ImageUrl: valueOr(in.ImageURL, ""),
		Address: *in.Address, City: valueOr(in.City, ""), Country: geo.Country(*in.Latitude, *in.Longitude),
		Latitude: *in.Latitude, Longitude: *in.Longitude, GeofenceRadiusM: valueOr(in.GeofenceRadiusM, defaultGeofenceM),
		StartsAt: sc.startsAt, EndsAt: sc.endsAt, Timezone: sc.zoneName,
		Recurrence: rule.kind, RecurrenceInterval: rule.interval, RecurrenceDays: rule.days,
		RecurrenceDayOfMonth: rule.dayOfMonth, RecurrenceWeekOfMonth: rule.weekOfMonth, RecurrenceWeekday: rule.wday,
		RecurrenceUntil: rule.until, OccurrencesThrough: through, SeriesEndsAt: seriesEnds,
		IsPaid: totals.isPaid, PriceFromKobo: totals.priceFrom, Capacity: totals.capacity,
		PlatformFeeBps: s.platformFeeBps, PlatformFeeFlatKobo: s.platformFeeFlat, FeeMode: valueOr(in.FeeMode, "absorbed"),
		DoorOpensMinutes: valueOr(in.DoorOpensMinutes, int32(DefaultDoorOpens/time.Minute)),
		ResaleEnabled:    valueOr(resale.Enabled, true), ResaleAllowBids: valueOr(resale.AllowBids, true),
		ResaleMaxMarkupPct: valueOr(resale.MaxMarkupPct, 25), ResaleBidWindowHours: valueOr(resale.BidWindowHours, 12),
	})
	if err != nil {
		return "", err
	}
	if err := queries.SyncParts(ctx, eventsdb.SyncPartsParams{
		EventID: eventID, SetTiers: true, Tiers: tiers,
		SetDates: true, AddedDates: encodeDates(dates, windowRow), MovedDates: []byte("[]"), DroppedDates: []string{},
	}); err != nil {
		return "", mapWriteError(err)
	}
	if in.Categories != nil && len(*in.Categories) > 0 {
		if err := syncCategories(ctx, queries, eventID, *in.Categories); err != nil {
			return "", err
		}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: organizer.UserID, Action: "event.created", SubjectType: "event", SubjectID: eventID,
		Metadata: map[string]any{"status": status, "recurrence": rule.kind, "dates": len(dates)},
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", mapWriteError(err)
	}
	return eventID, nil
}

// buildSchedule checks the times and the zone, and resolves the rule. With
// no recurrence sent, stored is kept (nil means a one-off).
func buildSchedule(startsAt, endsAt time.Time, zoneName string, recurrence *RecurrenceInput, stored *Rule) (schedule, error) {
	if err := checkTimes(startsAt, endsAt); err != nil {
		return schedule{}, err
	}
	zone, err := time.LoadLocation(zoneName)
	if err != nil {
		return schedule{}, invalid("timezone", "That time zone isn't one we know.")
	}
	sc := schedule{startsAt: startsAt, endsAt: endsAt, zone: zone, zoneName: zoneName}
	switch {
	case recurrence != nil:
		sc.rule, err = resolveRule(recurrence, startsAt.In(zone))
	case stored != nil:
		sc.rule = *stored
	default:
		sc.rule = Rule{Kind: "none", Interval: 1}
	}
	return sc, err
}

// access loads who the caller is to an event. A draft is its host's alone:
// anyone else, door staff included, gets "not found", so drafts can't be
// discovered by guessing ids.
func (s *Service) access(ctx context.Context, queries *eventsdb.Queries, eventID, userID string) (eventsdb.EventAccessRow, error) {
	row, err := queries.EventAccess(ctx, eventsdb.EventAccessParams{ID: eventID, ViewerID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, errNotFound
	}
	if err != nil {
		return row, err
	}
	if row.Status == "draft" && row.OrganizerID != userID {
		return row, errNotFound
	}
	return row, nil
}

// manage loads an event only its organizer may change.
func (s *Service) manage(ctx context.Context, queries *eventsdb.Queries, eventID, userID string) (eventsdb.EventAccessRow, error) {
	row, err := s.access(ctx, queries, eventID, userID)
	if err != nil {
		return row, err
	}
	if row.OrganizerID != userID {
		return row, errNotHost
	}
	return row, nil
}

// Update changes an event. Tiers, when sent, become exactly the list given;
// a tier that has sold tickets can't be removed or cut below what it sold.
// Changing the times, zone or repeat pattern re-plans the dates (see
// planDates): tickets follow their date, and a date people hold tickets
// for can't be dropped.
func (s *Service) Update(ctx context.Context, organizer auth.Principal, eventID string, raw EventInput) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	// Who may edit is settled before what they sent is looked at.
	current, err := s.manage(ctx, queries, eventID, organizer.UserID)
	if err != nil {
		return err
	}
	if current.Status == "cancelled" {
		return errCancelled
	}
	if raw.Publish {
		return invalid("publish", "Use the publish action to put an event live.")
	}
	in, err := raw.clean(false)
	if err != nil {
		return err
	}

	params := eventsdb.UpdateEventParams{
		ID: eventID, Name: in.Name, Description: in.Description, ImageUrl: in.ImageURL, Address: in.Address, City: in.City,
		Latitude: in.Latitude, Longitude: in.Longitude, GeofenceRadiusM: in.GeofenceRadiusM, FeeMode: in.FeeMode,
		DoorOpensMinutes: in.DoorOpensMinutes,
	}
	if in.Resale != nil {
		params.ResaleEnabled, params.ResaleAllowBids = in.Resale.Enabled, in.Resale.AllowBids
		params.ResaleMaxMarkupPct, params.ResaleBidWindowHours = in.Resale.MaxMarkupPct, in.Resale.BidWindowHours
	}
	parts := eventsdb.SyncPartsParams{EventID: eventID, Tiers: []byte("[]"), MovedDates: []byte("[]"), AddedDates: []byte("[]"), DroppedDates: []string{}}

	if in.Tiers != nil {
		var existing []soldTier
		if err := json.Unmarshal(current.Tiers, &existing); err != nil {
			return fmt.Errorf("events: reading tiers: %w", err)
		}
		if err := checkTierEdit(existing, *in.Tiers); err != nil {
			return err
		}
		tiers, totals := tierRows(*in.Tiers)
		if current.HasSales && totals.isPaid != current.IsPaid {
			return apierr.Conflict("TICKETS_SOLD", "Tickets have been sold, so the event can't switch between free and paid.")
		}
		params.IsPaid, params.PriceFromKobo, params.Capacity = &totals.isPaid, &totals.priceFrom, &totals.capacity
		parts.SetTiers, parts.Tiers = true, tiers
	}

	if in.StartsAt != nil || in.EndsAt != nil || in.Timezone != nil || in.Recurrence != nil {
		if err := s.replan(current, in, &params, &parts); err != nil {
			return err
		}
	}

	if in.Latitude != nil {
		country := geo.Country(*in.Latitude, *in.Longitude)
		params.Country = &country
	}
	// The venue follows the name and the pin; moving either finds (or makes) the venue again.
	if in.VenueName != nil || in.Latitude != nil {
		name := in.VenueName
		if name == nil {
			name = current.VenueName
		}
		latitude, longitude := current.Latitude, current.Longitude
		if in.Latitude != nil {
			latitude, longitude = *in.Latitude, *in.Longitude
		}
		venueID, err := s.venueFor(ctx, queries, name, latitude, longitude)
		if err != nil {
			return err
		}
		params.SetVenue, params.VenueID = true, venueID
	}
	if in.Categories != nil {
		params.SetCategories, params.Slugs = true, *in.Categories
	}

	params.ChangeMessage, params.AuthorID = changeMessage(in), &organizer.UserID
	result, err := queries.UpdateEvent(ctx, params)
	if err != nil {
		return err
	}
	if !result.Updated {
		return errCancelled
	}
	if in.Categories != nil && int(result.Matched) != len(*in.Categories) {
		return invalid("categories", "That category doesn't exist.")
	}
	if parts.SetTiers || parts.SetDates {
		if err := queries.SyncParts(ctx, parts); err != nil {
			return mapWriteError(err)
		}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: organizer.UserID, Action: "event.updated", SubjectType: "event", SubjectID: eventID,
		Metadata: map[string]any{"rescheduled": parts.SetDates},
	}); err != nil {
		return err
	}
	return mapWriteError(tx.Commit(ctx))
}

// replan works out the new schedule and how the stored dates move to it.
func (s *Service) replan(current eventsdb.EventAccessRow, in EventInput, params *eventsdb.UpdateEventParams, parts *eventsdb.SyncPartsParams) error {
	stored := ruleFromStored(current.Recurrence, current.RecurrenceInterval, current.RecurrenceDays,
		current.RecurrenceDayOfMonth, current.RecurrenceWeekOfMonth, current.RecurrenceWeekday, current.RecurrenceUntil)
	sc, err := buildSchedule(valueOr(in.StartsAt, current.StartsAt), valueOr(in.EndsAt, current.EndsAt),
		valueOr(in.Timezone, current.Timezone), in.Recurrence, &stored)
	if err != nil {
		return err
	}
	now := s.now()
	next, err := sc.dates(now)
	if err != nil {
		return err
	}
	var existing []storedDate
	if err := json.Unmarshal(current.Dates, &existing); err != nil {
		return fmt.Errorf("events: reading dates: %w", err)
	}
	plan, err := planDates(existing, next, sc, now)
	if err != nil {
		return err
	}
	if current.Status == "published" && !plan.seriesEnds.After(now) {
		return apierr.BadRequest("EVENT_IN_PAST", "That would put every date of a live event in the past.")
	}

	rule := toStored(sc.rule)
	params.SetSchedule = true
	params.StartsAt, params.EndsAt, params.Timezone = sc.startsAt, sc.endsAt, sc.zoneName
	params.Recurrence, params.RecurrenceInterval, params.RecurrenceDays = rule.kind, rule.interval, rule.days
	params.RecurrenceDayOfMonth, params.RecurrenceWeekOfMonth, params.RecurrenceWeekday = rule.dayOfMonth, rule.weekOfMonth, rule.wday
	params.RecurrenceUntil, params.SeriesEndsAt = rule.until, plan.seriesEnds
	if sc.recurring() {
		horizon := horizonFor(sc.startsAt, now)
		params.OccurrencesThrough = &horizon
	}
	parts.SetDates = true
	parts.MovedDates = encodeDates(plan.moved, movedRow)
	parts.AddedDates = encodeDates(plan.added, windowRow)
	parts.DroppedDates = append([]string{}, plan.dropped...)
	return nil
}

type soldTier struct {
	ID   string `json:"id"`
	Sold int32  `json:"sold"` // most taken on any one date, sold or held
	// Ordered is true once anyone has started buying it: it can't be removed.
	Ordered bool `json:"ordered"`
}

func checkTierEdit(existing []soldTier, next []TierInput) error {
	kept := map[string]TierInput{}
	for _, tier := range next {
		if tier.ID != nil {
			kept[*tier.ID] = tier
		}
	}
	known := map[string]bool{}
	for _, tier := range existing {
		known[tier.ID] = true
		replacement, stays := kept[tier.ID]
		if (tier.Sold > 0 || tier.Ordered) && !stays {
			return apierr.Conflict("TIER_HAS_SALES", "A ticket type that has sold tickets can't be removed.")
		}
		if stays && replacement.Quantity < tier.Sold {
			return apierr.Conflict("TIER_HAS_SALES", fmt.Sprintf("%s has sold %d, so it can't go below that.", replacement.Name, tier.Sold))
		}
	}
	for id := range kept {
		if !known[id] {
			return invalid("tiers.id", "That ticket type doesn't belong to this event.")
		}
	}
	return nil
}

// Publish puts a draft live. An event that has already ended can't go live.
func (s *Service) Publish(ctx context.Context, organizer auth.Principal, eventID string) error {
	current, err := s.manage(ctx, s.queries, eventID, organizer.UserID)
	if err != nil {
		return err
	}
	switch current.Status {
	case "published":
		return nil
	case "cancelled":
		return errCancelled
	}
	if !current.HasTiers {
		return apierr.BadRequest("TIERS_REQUIRED", "Add at least one kind of ticket first.")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	published, err := s.queries.WithTx(tx).PublishEvent(ctx, eventID)
	if err != nil {
		return err
	}
	if published == 0 {
		return apierr.BadRequest("EVENT_IN_PAST", "This event has already ended, so it can't go live.")
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: organizer.UserID, Action: "event.published", SubjectType: "event", SubjectID: eventID,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Unpublish takes a published event back to draft, off sale and out of
// sight, while nobody has bought or started buying a ticket.
func (s *Service) Unpublish(ctx context.Context, organizer auth.Principal, eventID string) error {
	current, err := s.manage(ctx, s.queries, eventID, organizer.UserID)
	if err != nil {
		return err
	}
	switch current.Status {
	case "draft":
		return nil
	case "cancelled":
		return errCancelled
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	changed, err := s.queries.WithTx(tx).UnpublishEvent(ctx, eventID)
	if err != nil {
		return err
	}
	if changed == 0 {
		return apierr.Conflict("TICKETS_SOLD", "People have bought, or started buying, tickets for this event. Cancel it instead, so they're refunded.")
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: organizer.UserID, Action: "event.unpublished", SubjectType: "event", SubjectID: eventID,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Delete removes an event nobody holds a ticket for. Once tickets are sold
// an event can only be cancelled, which refunds them (door milestone).
func (s *Service) Delete(ctx context.Context, organizer auth.Principal, eventID string) error {
	current, err := s.manage(ctx, s.queries, eventID, organizer.UserID)
	if err != nil {
		return err
	}
	if current.HasSales {
		return apierr.Conflict("TICKETS_SOLD", "People have bought, or started buying, tickets for this event. Cancel it instead, so they're refunded.")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	deleted, err := s.queries.WithTx(tx).DeleteEvent(ctx, eventID)
	if err != nil {
		return err
	}
	if deleted == 0 {
		return apierr.Conflict("TICKETS_SOLD", "People hold tickets for this event. Cancel it instead, so they're refunded.")
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: organizer.UserID, Action: "event.deleted", SubjectType: "event", SubjectID: eventID,
		Metadata: map[string]any{"status": current.Status},
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- door staff ----

type StaffMember struct {
	ID        string    `json:"id"`
	FullName  string    `json:"fullName"`
	Handle    *string   `json:"handle"`
	AvatarURL string    `json:"avatarUrl"`
	Role      string    `json:"role"`
	AddedAt   time.Time `json:"addedAt"`
}

func (s *Service) Staff(ctx context.Context, organizer auth.Principal, eventID string) ([]StaffMember, error) {
	if _, err := s.manage(ctx, s.queries, eventID, organizer.UserID); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListStaff(ctx, eventID)
	if err != nil {
		return nil, err
	}
	staff := make([]StaffMember, 0, len(rows))
	for _, row := range rows {
		staff = append(staff, StaffMember{ID: row.ID, FullName: row.FullName, Handle: row.Handle, AvatarURL: row.AvatarUrl, Role: row.Role, AddedAt: row.AddedAt})
	}
	return staff, nil
}

// AddStaff lets someone check tickets in at the door, and tells them.
func (s *Service) AddStaff(ctx context.Context, organizer auth.Principal, eventID, userID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	current, err := s.manage(ctx, queries, eventID, organizer.UserID)
	if err != nil {
		return err
	}
	if current.Status == "cancelled" {
		return errCancelled
	}
	if userID == organizer.UserID {
		return apierr.BadRequest("STAFF_SELF", "You already run this event.")
	}
	result, err := queries.AddStaff(ctx, eventsdb.AddStaffParams{EventID: eventID, UserID: userID, OrganizerID: organizer.UserID, MaxStaff: maxStaff})
	if err != nil {
		return err
	}
	switch {
	case !result.Found:
		return apierr.New(404, "USER_NOT_FOUND", "We couldn't find that person.")
	case result.Already && !result.Added:
		return nil
	case !result.Added:
		return apierr.Conflict("STAFF_LIMIT", "An event can have up to 50 door staff.")
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: organizer.UserID, Action: "event.staff_added", SubjectType: "event", SubjectID: eventID,
		Metadata: map[string]any{"userId": userID},
	}); err != nil {
		return err
	}
	if s.notifier != nil {
		if _, err := s.notifier.Send(ctx, tx, notify.Notification{
			UserID: userID, ActorID: organizer.UserID, EventID: eventID, Kind: notify.KindDoorStaffAdded,
			Title: result.EventName, Body: result.OrganizerName + " added you to the door team. You can check tickets in.",
			// Once per event: removing and re-adding someone can't be used to buzz them.
			DedupeKey: "door_staff:" + eventID,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Service) RemoveStaff(ctx context.Context, organizer auth.Principal, eventID, userID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if _, err := s.manage(ctx, queries, eventID, organizer.UserID); err != nil {
		return err
	}
	removed, err := queries.RemoveStaff(ctx, eventsdb.RemoveStaffParams{EventID: eventID, UserID: userID})
	if err != nil || removed == 0 {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: organizer.UserID, Action: "event.staff_removed", SubjectType: "event", SubjectID: eventID,
		Metadata: map[string]any{"userId": userID},
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- saving ----

type SavedState struct {
	Saved      bool  `json:"saved"`
	SavedCount int32 `json:"savedCount"`
}

func (s *Service) Save(ctx context.Context, viewer auth.Principal, eventID string) (SavedState, error) {
	if _, err := s.queries.SaveEvent(ctx, eventsdb.SaveEventParams{UserID: viewer.UserID, EventID: eventID}); err != nil {
		return SavedState{}, err
	}
	return s.savedState(ctx, viewer, eventID)
}

func (s *Service) Unsave(ctx context.Context, viewer auth.Principal, eventID string) (SavedState, error) {
	if err := s.queries.UnsaveEvent(ctx, eventsdb.UnsaveEventParams{UserID: viewer.UserID, EventID: eventID}); err != nil {
		return SavedState{}, err
	}
	return s.savedState(ctx, viewer, eventID)
}

func (s *Service) savedState(ctx context.Context, viewer auth.Principal, eventID string) (SavedState, error) {
	row, err := s.queries.SavedState(ctx, eventsdb.SavedStateParams{UserID: viewer.UserID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return SavedState{}, errNotFound
	}
	if err != nil {
		return SavedState{}, err
	}
	return SavedState{Saved: row.Saved, SavedCount: row.SavedCount}, nil
}

// ---- lists ----

// Card is an event as it appears in any list. For a series, the times are
// its next date's (DateID), so a card always shows when you can go next.
type Card struct {
	ID            string    `json:"id"`
	Status        string    `json:"status"`
	Name          string    `json:"name"`
	ImageURL      string    `json:"imageUrl"`
	StartsAt      time.Time `json:"startsAt"`
	EndsAt        time.Time `json:"endsAt"`
	DateID        *string   `json:"dateId"`
	Repeats       bool      `json:"repeats"`
	Timezone      string    `json:"timezone"`
	VenueName     *string   `json:"venueName"`
	Address       string    `json:"address"`
	City          string    `json:"city"`
	IsPaid        bool      `json:"isPaid"`
	PriceFromKobo int64     `json:"priceFromKobo"`
	Currency      string    `json:"currency"`
}

type CardPage[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

func (s *Service) Saved(ctx context.Context, viewer auth.Principal, upcoming bool, rawCursor string, limit int32) (CardPage[Card], error) {
	beforeAt, beforeID, err := cursor.Decode(rawCursor)
	if err != nil {
		return CardPage[Card]{}, err
	}
	rows, err := s.queries.ListSaved(ctx, eventsdb.ListSavedParams{UserID: viewer.UserID, Upcoming: upcoming, BeforeAt: beforeAt, BeforeID: beforeID, RowLimit: limit + 1})
	if err != nil {
		return CardPage[Card]{}, err
	}
	page := CardPage[Card]{Items: []Card{}}
	for i, row := range rows {
		if i == int(limit) {
			last := rows[i-1]
			next := cursor.Encode(last.SavedAt, last.ID)
			page.NextCursor = &next
			break
		}
		page.Items = append(page.Items, Card{
			ID: row.ID, Status: row.Status, Name: row.Name, ImageURL: row.ImageUrl, StartsAt: row.StartsAt, EndsAt: row.EndsAt,
			DateID: nonEmpty(row.DateID), Repeats: row.Recurrence != "none", Timezone: row.Timezone, VenueName: row.VenueName, Address: row.Address, City: row.City,
			IsPaid: row.IsPaid, PriceFromKobo: row.PriceFromKobo, Currency: row.Currency,
		})
	}
	return page, nil
}

type HostingCard struct {
	Card
	// Role is "organizer" or "staff".
	Role string `json:"role"`
	// Sold and Capacity are for the date shown (every date once the series
	// is over). The organizer's only.
	Sold     *int32 `json:"sold,omitempty"`
	Capacity *int32 `json:"capacity,omitempty"`
}

// Hosting lists the events the caller runs or works the door at.
func (s *Service) Hosting(ctx context.Context, viewer auth.Principal, upcoming bool, rawCursor string, limit int32) (CardPage[HostingCard], error) {
	afterAt, afterID, err := cursor.Decode(rawCursor)
	if err != nil {
		return CardPage[HostingCard]{}, err
	}
	rows, err := s.queries.ListHosting(ctx, eventsdb.ListHostingParams{UserID: viewer.UserID, Upcoming: upcoming, AfterAt: afterAt, AfterID: afterID, RowLimit: limit + 1})
	if err != nil {
		return CardPage[HostingCard]{}, err
	}
	page := CardPage[HostingCard]{Items: []HostingCard{}}
	for i, row := range rows {
		if i == int(limit) {
			last := rows[i-1]
			next := cursor.Encode(last.SortAt, last.ID)
			page.NextCursor = &next
			break
		}
		role := "staff"
		if row.IsOrganizer {
			role = "organizer"
		}
		card := HostingCard{Role: role, Card: Card{
			ID: row.ID, Status: row.Status, Name: row.Name, ImageURL: row.ImageUrl, StartsAt: row.StartsAt, EndsAt: row.EndsAt,
			DateID: nonEmpty(row.DateID), Repeats: row.Recurrence != "none", Timezone: row.Timezone, VenueName: row.VenueName, Address: row.Address, City: row.City,
			IsPaid: row.IsPaid, PriceFromKobo: row.PriceFromKobo, Currency: row.Currency,
		}}
		if row.IsOrganizer {
			card.Sold, card.Capacity = &row.Sold, &row.Capacity
		}
		page.Items = append(page.Items, card)
	}
	return page, nil
}

// HostingBlocker stops an account being deleted while it hosts upcoming
// events: people holding tickets would be left with nobody to answer.
func (s *Service) HostingBlocker(ctx context.Context, userID string) ([]identity.Blocker, error) {
	count, err := s.queries.HostingBlockers(ctx, userID)
	if err != nil || count == 0 {
		return nil, err
	}
	return []identity.Blocker{{Code: "HOSTING", Count: int(count), Message: "Cancel your upcoming events or let them finish first."}}, nil
}

func nonEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// ---- dates ----

// ExtendSeries stores the next stretch of dates for open-ended series, so a
// weekly event always has a year of dates ahead. The worker runs it daily.
func (s *Service) ExtendSeries(ctx context.Context) (int, error) {
	now := s.now()
	rows, err := s.queries.SeriesToExtend(ctx, now.Add(seriesHorizon-24*time.Hour))
	if err != nil {
		return 0, err
	}
	extended := 0
	for _, row := range rows {
		zone, err := time.LoadLocation(row.Timezone)
		if err != nil || row.OccurrencesThrough == nil {
			continue
		}
		rule := ruleFromStored(row.Recurrence, row.RecurrenceInterval, row.RecurrenceDays,
			row.RecurrenceDayOfMonth, row.RecurrenceWeekOfMonth, row.RecurrenceWeekday, row.RecurrenceUntil)
		horizon := now.Add(seriesHorizon)
		var fresh []Window
		for _, date := range Dates(row.StartsAt, row.EndsAt, rule, zone, horizon) {
			if !date.StartsAt.Before(*row.OccurrencesThrough) {
				fresh = append(fresh, date)
			}
		}
		if err := s.queries.ExtendSeries(ctx, eventsdb.ExtendSeriesParams{
			EventID: row.ID, Through: horizon, Dates: encodeDates(fresh, windowRow),
		}); err != nil {
			return extended, fmt.Errorf("events: extending %s: %w", row.ID, err)
		}
		extended++
	}
	return extended, nil
}

func valueOr[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}

// changeMessage tells ticket holders, in plain words, what an edit changed.
func changeMessage(in EventInput) *string {
	var changes []string
	add := func(changed bool, what string) {
		if changed {
			changes = append(changes, what)
		}
	}
	add(in.Name != nil, "the name")
	add(in.StartsAt != nil || in.EndsAt != nil || in.Timezone != nil, "the time")
	add(in.DoorOpensMinutes != nil, "when doors open")
	add(in.Resale != nil && in.Resale.Enabled != nil, "whether tickets can be resold")
	add(in.Recurrence != nil, "which dates it runs on")
	add(in.Address != nil || in.Latitude != nil || in.VenueName != nil || in.City != nil, "where it is")
	add(in.Description != nil, "the details")
	add(in.ImageURL != nil, "the poster")
	add(in.Tiers != nil, "the tickets on sale")
	if len(changes) == 0 {
		return nil
	}
	list := changes[0]
	if len(changes) > 1 {
		list = strings.Join(changes[:len(changes)-1], ", ") + " and " + changes[len(changes)-1]
	}
	message := "The organizer changed " + list + ". Open the event in Vera to see the latest."
	return &message
}
