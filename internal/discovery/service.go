// Package discovery is how people find events: Home, the Discover list,
// the map, the calendar and search. It reads dates, not events, so a weekly
// night appears on the Friday you're looking at.
package discovery

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
	"github.com/use-vera/backend/internal/discovery/discoverydb"
	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/people"
)

const homeAhead = 60 * 24 * time.Hour

// soon puts what's near first: the next 7 days, then up to 30, then later.
// What someone likes, or what's popular, decides within each. Paid places
// don't go by this: they keep theirs however far off the event is.
func soon(startsAt, now time.Time) int {
	switch {
	case startsAt.Before(now.AddDate(0, 0, 7)):
		return 0
	case startsAt.Before(now.AddDate(0, 0, 30)):
		return 1
	}
	return 2
}

type Service struct {
	pool    *pgxpool.Pool
	queries *discoverydb.Queries
	people  *people.Service
	now     func() time.Time
}

func NewService(pool *pgxpool.Pool, peopleService *people.Service) *Service {
	return &Service{pool: pool, queries: discoverydb.New(pool), people: peopleService, now: time.Now}
}

// Card is an event at one of its dates, as lists show it.
type Card struct {
	events.Card
	Saved bool `json:"saved"`
}

func card(dateID string, startsAt, endsAt time.Time, id, status, name, image, recurrence, zone, address, city string,
	isPaid bool, priceFrom int64, currency string, venue *string, saved bool) Card {
	return Card{Saved: saved, Card: events.Card{
		ID: id, Status: status, Name: name, ImageURL: image, StartsAt: startsAt, EndsAt: endsAt, DateID: &dateID,
		Repeats: recurrence != "none", Timezone: zone, VenueName: venue, Address: address, City: city,
		IsPaid: isPaid, PriceFromKobo: priceFrom, Currency: currency,
	}}
}

// ---- Home ----

// Match says why an event was picked for someone.
type Match struct {
	Score   int      `json:"score"`
	Reasons []string `json:"reasons"`
}

type HomeCard struct {
	Card
	Match         *Match `json:"match,omitempty"`
	SavesThisWeek int32  `json:"savesThisWeek,omitempty"`
	// FriendsGoing names up to 3 people the viewer follows who are going.
	FriendsGoing      []string `json:"friendsGoing"`
	FriendsGoingCount int      `json:"friendsGoingCount"`
	// Friends is the same people as cards, up to 5, for their faces.
	Friends []Friend `json:"friends"`
	// AdID is set on a featured card: what a view or a tap counts against.
	AdID string `json:"adId,omitempty"`
}

type Friend struct {
	ID        string  `json:"id"`
	FullName  string  `json:"fullName"`
	Handle    *string `json:"handle"`
	AvatarURL string  `json:"avatarUrl"`
}

// NextNight is the viewer's next date with tickets.
type NextNight struct {
	Card
	Tickets int32 `json:"tickets"`
}

type HomeDay struct {
	Date  string     `json:"date"`
	Items []HomeCard `json:"items"`
}

// Home is everything the Home screen shows, in one call. "Friends going"
// and "trending" join it once tickets exist.
type Home struct {
	City string `json:"city"`
	// Featured is paid placement: events featured today, near the viewer.
	Featured []HomeCard `json:"featured"`
	// NextNight is the soonest date the viewer holds tickets for, if any.
	NextNight *NextNight `json:"nextNight"`
	// FriendsGoing is where the people the viewer follows are going.
	FriendsGoing []HomeCard `json:"friendsGoing"`
	// ForYou is ranked by the person's scenes and the hosts they follow.
	ForYou []HomeCard `json:"forYou"`
	// Weekend is this Friday to Sunday, day by day.
	Weekend []HomeDay `json:"weekend"`
	// StartHere is for someone Vera knows little about yet: the most-saved
	// nights this week, else the soonest.
	StartHere []HomeCard        `json:"startHere"`
	Scenes    []events.Category `json:"scenes"`
}

// score ranks a date for a person. Only picks with a real reason count:
// being in their city isn't one, because Home only shows their city.
func score(row discoverydb.HomeCandidatesRow, preferred map[string]bool) *Match {
	match := &Match{Reasons: []string{}}
	hits := 0
	for _, slug := range row.Categories {
		if preferred[slug] {
			hits++
		}
	}
	switch {
	case hits > 1:
		match.Score += 40
	case hits == 1:
		match.Score += 32
	}
	if hits > 0 {
		match.Reasons = append(match.Reasons, "One of your scenes")
	}
	if row.HostFollowed {
		match.Score += 15
		match.Reasons = append(match.Reasons, "A host you follow")
	}
	if n := len(row.FriendsGoing); n > 0 {
		match.Score += min(15, n*6)
		if n == 1 {
			match.Reasons = append(match.Reasons, "A friend is going")
		} else {
			match.Reasons = append(match.Reasons, fmt.Sprintf("%d friends are going", n))
		}
	}
	if len(match.Reasons) == 0 {
		return nil
	}
	return match
}

func homeCard(row discoverydb.HomeCandidatesRow, match *Match) HomeCard {
	friends := row.FriendsGoing
	if friends == nil {
		friends = []string{}
	}
	people := []Friend{}
	// Written by the query itself, so it always reads; an empty list if not.
	_ = json.Unmarshal(row.FriendPeople, &people)
	return HomeCard{Match: match, SavesThisWeek: row.SavesThisWeek, FriendsGoing: friends[:min(len(friends), 3)], FriendsGoingCount: len(friends), Friends: people, Card: card(
		row.DateID, row.StartsAt, row.EndsAt, row.ID, row.Status, row.Name, row.ImageUrl, row.Recurrence, row.Timezone,
		row.Address, row.City, row.IsPaid, row.PriceFromKobo, row.Currency, row.VenueName, row.Saved)}
}

func (s *Service) Home(ctx context.Context, viewer auth.Principal, zone *time.Location) (Home, error) {
	me, err := s.queries.HomeViewer(ctx, viewer.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Home{}, apierr.Unauthorized("Your session has ended. Sign in again.")
	}
	if err != nil {
		return Home{}, err
	}
	home := Home{City: me.City, Featured: []HomeCard{}, ForYou: []HomeCard{}, FriendsGoing: []HomeCard{}, Weekend: []HomeDay{}, StartHere: []HomeCard{}}
	if err := json.Unmarshal(me.Scenes, &home.Scenes); err != nil {
		return Home{}, fmt.Errorf("discovery: reading scenes: %w", err)
	}

	now := s.now()
	params := discoverydb.HomeCandidatesParams{ViewerID: viewer.UserID, Until: now.Add(homeAhead)}
	if me.City != "" {
		params.City = &me.City
	}
	rows, err := s.queries.HomeCandidates(ctx, params)
	if err != nil {
		return Home{}, err
	}
	// The query puts friends' dates early only so they survive its limit;
	// from here on it's featured first, then soonest.
	slices.SortStableFunc(rows, func(a, b discoverydb.HomeCandidatesRow) int {
		if a.Featured != b.Featured {
			if a.Featured {
				return -1
			}
			return 1
		}
		return a.StartsAt.Compare(b.StartsAt)
	})
	preferred := map[string]bool{}
	for _, slug := range me.PreferredCategories {
		preferred[slug] = true
	}

	// Each event once in For you and Start here, at its next date. Rows come soonest first.
	type ranked struct {
		row   discoverydb.HomeCandidatesRow
		match *Match
	}
	seen := map[string]bool{}
	var next []ranked
	for _, row := range rows {
		if !seen[row.ID] {
			seen[row.ID] = true
			next = append(next, ranked{row, score(row, preferred)})
		}
	}

	// A featured event further off than Home looks is here because its place
	// was paid for; it's only shown as featured.
	near := func(r ranked) bool { return r.row.StartsAt.Before(params.Until) }

	var picks []ranked
	for _, r := range next {
		if r.match != nil && near(r) {
			picks = append(picks, r)
		}
	}
	slices.SortStableFunc(picks, func(a, b ranked) int {
		return cmp.Or(soon(a.row.StartsAt, now)-soon(b.row.StartsAt, now), b.match.Score-a.match.Score)
	})
	for _, r := range picks[:min(len(picks), 10)] {
		home.ForYou = append(home.ForYou, homeCard(r.row, r.match))
	}

	// As many as there are places, since every one was paid for, and the least
	// seen today first, so the end of the row gets its turn at the front.
	var paid []ranked
	for _, r := range next {
		if r.row.Featured {
			paid = append(paid, r)
		}
	}
	slices.SortStableFunc(paid, func(a, b ranked) int { return int(a.row.AdViews - b.row.AdViews) })
	for _, r := range paid {
		featured := homeCard(r.row, r.match)
		featured.AdID = r.row.AdID
		home.Featured = append(home.Featured, featured)
	}

	// Each event once, at the first date a friend is going to: for a repeating
	// event that may not be its next one.
	var social []ranked
	withFriends := map[string]bool{}
	for _, row := range rows {
		if len(row.FriendsGoing) > 0 && !withFriends[row.ID] && row.StartsAt.Before(params.Until) {
			withFriends[row.ID] = true
			social = append(social, ranked{row, score(row, preferred)})
		}
	}
	slices.SortStableFunc(social, func(a, b ranked) int {
		return cmp.Or(soon(a.row.StartsAt, now)-soon(b.row.StartsAt, now), len(b.row.FriendsGoing)-len(a.row.FriendsGoing))
	})
	for _, r := range social[:min(len(social), 8)] {
		home.FriendsGoing = append(home.FriendsGoing, homeCard(r.row, r.match))
	}

	if night, err := s.queries.NextNight(ctx, viewer.UserID); err == nil {
		home.NextNight = &NextNight{Tickets: night.Tickets, Card: card(night.DateID, night.StartsAt, night.EndsAt, night.ID, night.Status,
			night.Name, night.ImageUrl, night.Recurrence, night.Timezone, night.Address, night.City, night.IsPaid,
			night.PriceFromKobo, night.Currency, night.VenueName, false)}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Home{}, err
	}

	if len(home.ForYou) == 0 {
		popular := slices.DeleteFunc(slices.Clone(next), func(r ranked) bool { return !near(r) })
		slices.SortStableFunc(popular, func(a, b ranked) int {
			return cmp.Or(soon(a.row.StartsAt, now)-soon(b.row.StartsAt, now), int(b.row.SavesThisWeek-a.row.SavesThisWeek))
		})
		for _, r := range popular[:min(len(popular), 5)] {
			home.StartHere = append(home.StartHere, homeCard(r.row, nil))
		}
	}

	// The weekend, day by day: every date that touches the day, best match first.
	friday, _ := weekend(now.In(zone))
	for offset := range 3 {
		day := friday.AddDate(0, 0, offset)
		dayEnd := day.AddDate(0, 0, 1)
		if !dayEnd.After(now) {
			continue
		}
		var items []ranked
		for _, row := range rows {
			if row.StartsAt.Before(dayEnd) && row.EndsAt.After(day) {
				items = append(items, ranked{row, score(row, preferred)})
			}
		}
		slices.SortStableFunc(items, func(a, b ranked) int { return scoreOf(b.match) - scoreOf(a.match) })
		out := HomeDay{Date: day.Format(time.DateOnly), Items: []HomeCard{}}
		for _, r := range items[:min(len(items), 8)] {
			out.Items = append(out.Items, homeCard(r.row, r.match))
		}
		home.Weekend = append(home.Weekend, out)
	}
	return home, nil
}

// FeaturedCard is a card with what its views and taps count against.
type FeaturedCard struct {
	Card
	AdID string `json:"adId"`
}

// Featured is the events paid to be featured today, for people without a
// Home: anyone, signed in or not.
func (s *Service) Featured(ctx context.Context, viewer auth.Principal, city string) ([]FeaturedCard, error) {
	rows, err := s.queries.FeaturedToday(ctx, discoverydb.FeaturedTodayParams{ViewerID: viewerID(viewer), City: optional(city)})
	if err != nil {
		return nil, err
	}
	out := make([]FeaturedCard, 0, len(rows))
	for _, r := range rows {
		out = append(out, FeaturedCard{AdID: r.AdID, Card: card(r.DateID, r.StartsAt, r.EndsAt, r.ID, r.Status, r.Name, r.ImageUrl, r.Recurrence, r.Timezone,
			r.Address, r.City, r.IsPaid, r.PriceFromKobo, r.Currency, r.VenueName, r.Saved)})
	}
	return out, nil
}

func scoreOf(m *Match) int {
	if m == nil {
		return 0
	}
	return m.Score
}

// ---- Discover ----

type Filters struct {
	When, On, Category, City string
	Free                     bool
	PriceMax                 *int64
	NearLat, NearLng         *float64
	RadiusM                  float64
	Zone                     *time.Location
}

type DiscoverQuery struct {
	Filters
	Cheapest bool
	Cursor   string
	Limit    int32
}

type CardPage struct {
	Items      []Card  `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

func viewerID(viewer auth.Principal) *string {
	if viewer.UserID == "" {
		return nil
	}
	return &viewer.UserID
}

func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func (s *Service) Discover(ctx context.Context, viewer auth.Principal, q DiscoverQuery) (CardPage, error) {
	w, err := windowFor(q.When, q.On, s.now(), q.Zone)
	if err != nil {
		return CardPage{}, err
	}
	params := discoverydb.DiscoverParams{
		ViewerID: viewerID(viewer), WindowFrom: w.from, WindowTo: w.to, LiveOnly: w.live, FreeOnly: q.Free,
		PriceMax: q.PriceMax, City: optional(q.City), Category: optional(q.Category),
		NearLat: q.NearLat, NearLng: q.NearLng, RadiusM: q.RadiusM, Cheapest: q.Cheapest, RowLimit: q.Limit + 1,
	}
	if q.Cheapest {
		params.AfterPrice, params.AfterAt, params.AfterID, err = cursor.DecodeRanked(q.Cursor)
	} else {
		params.AfterAt, params.AfterID, err = cursor.Decode(q.Cursor)
	}
	if err != nil {
		return CardPage{}, err
	}
	rows, err := s.queries.Discover(ctx, params)
	if err != nil {
		return CardPage{}, err
	}
	page := CardPage{Items: []Card{}}
	for i, row := range rows {
		if i == int(q.Limit) {
			last := rows[i-1]
			next := cursor.Encode(last.StartsAt, last.DateID)
			if q.Cheapest {
				next = cursor.EncodeRanked(last.PriceFromKobo, last.StartsAt, last.DateID)
			}
			page.NextCursor = &next
			break
		}
		page.Items = append(page.Items, card(row.DateID, row.StartsAt, row.EndsAt, row.ID, row.Status, row.Name, row.ImageUrl,
			row.Recurrence, row.Timezone, row.Address, row.City, row.IsPaid, row.PriceFromKobo, row.Currency, row.VenueName, row.Saved))
	}
	return page, nil
}

// ---- Map ----

type Pin struct {
	EventID       string    `json:"eventId"`
	DateID        string    `json:"dateId"`
	Name          string    `json:"name"`
	ImageURL      string    `json:"imageUrl"`
	Latitude      float64   `json:"latitude"`
	Longitude     float64   `json:"longitude"`
	StartsAt      time.Time `json:"startsAt"`
	EndsAt        time.Time `json:"endsAt"`
	VenueName     *string   `json:"venueName"`
	IsPaid        bool      `json:"isPaid"`
	PriceFromKobo int64     `json:"priceFromKobo"`
	Currency      string    `json:"currency"`
	LiveNow       bool      `json:"liveNow"`
	SoldOut       bool      `json:"soldOut"`
}

func (s *Service) Map(ctx context.Context, viewer auth.Principal, f Filters, limit int32) ([]Pin, error) {
	w, err := windowFor(f.When, f.On, s.now(), f.Zone)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries.MapPins(ctx, discoverydb.MapPinsParams{
		ViewerID: viewerID(viewer), WindowFrom: w.from, WindowTo: w.to, LiveOnly: w.live, FreeOnly: f.Free,
		PriceMax: f.PriceMax, Category: optional(f.Category), Lat: *f.NearLat, Lng: *f.NearLng, RadiusM: f.RadiusM, RowLimit: limit,
	})
	if err != nil {
		return nil, err
	}
	pins := make([]Pin, 0, len(rows))
	for _, row := range rows {
		pins = append(pins, Pin{
			EventID: row.ID, DateID: row.DateID, Name: row.Name, ImageURL: row.ImageUrl, Latitude: row.Latitude, Longitude: row.Longitude,
			StartsAt: row.StartsAt, EndsAt: row.EndsAt, VenueName: row.VenueName, IsPaid: row.IsPaid, PriceFromKobo: row.PriceFromKobo,
			Currency: row.Currency, LiveNow: row.LiveNow != nil && *row.LiveNow, SoldOut: row.SoldOut != nil && *row.SoldOut,
		})
	}
	return pins, nil
}

// ---- Calendar ----

type CalendarDay struct {
	Date   string `json:"date"`
	Events int32  `json:"events"`
}

type Calendar struct {
	Month string        `json:"month"`
	Days  []CalendarDay `json:"days"`
}

// Calendar counts the events starting on each day of a month (YYYY-MM).
func (s *Service) Calendar(ctx context.Context, viewer auth.Principal, month string, f Filters, zoneName string) (Calendar, error) {
	start, err := time.ParseInLocation("2006-01", month, f.Zone)
	if err != nil {
		return Calendar{}, invalid("month", "Send a month as YYYY-MM.")
	}
	now := s.now().In(f.Zone)
	if start.Before(time.Date(now.Year()-1, now.Month(), 1, 0, 0, 0, 0, f.Zone)) || start.After(now.AddDate(2, 0, 0)) {
		return Calendar{}, invalid("month", "Pick a month from last year to two years ahead.")
	}
	rows, err := s.queries.CalendarMonth(ctx, discoverydb.CalendarMonthParams{
		Zone: zoneName, MonthFrom: start, MonthTo: start.AddDate(0, 1, 0), FreeOnly: f.Free,
		City: optional(f.City), Category: optional(f.Category), ViewerID: viewerID(viewer),
	})
	if err != nil {
		return Calendar{}, err
	}
	calendar := Calendar{Month: month, Days: make([]CalendarDay, 0, len(rows))}
	for _, row := range rows {
		calendar.Days = append(calendar.Days, CalendarDay{Date: row.Day, Events: row.Events})
	}
	return calendar, nil
}

// ---- Search ----

type VenueResult struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Verified       bool   `json:"verified"`
	UpcomingEvents int32  `json:"upcomingEvents"`
}

type SearchResult struct {
	Events []Card        `json:"events"`
	People []people.Card `json:"people"`
	Venues []VenueResult `json:"venues"`
}

func escapeLike(term string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(term)
}

// Search looks for events, people and places in one call. People are only
// searched for someone signed in, so blocks can be respected.
func (s *Service) Search(ctx context.Context, viewer auth.Principal, term string, limit int32) (SearchResult, error) {
	result := SearchResult{Events: []Card{}, People: []people.Card{}, Venues: []VenueResult{}}
	term = strings.TrimSpace(term)
	if len([]rune(term)) < 2 {
		return result, nil
	}
	pattern, prefix := "%"+escapeLike(term)+"%", escapeLike(term)+"%"

	eventRows, err := s.queries.SearchEvents(ctx, discoverydb.SearchEventsParams{
		ViewerID: viewerID(viewer), Pattern: pattern, Prefix: prefix, Term: term, RowLimit: limit,
	})
	if err != nil {
		return result, err
	}
	for _, row := range eventRows {
		result.Events = append(result.Events, card(row.DateID, row.StartsAt, row.EndsAt, row.ID, row.Status, row.Name, row.ImageUrl,
			row.Recurrence, row.Timezone, row.Address, row.City, row.IsPaid, row.PriceFromKobo, row.Currency, row.VenueName, row.Saved))
	}

	venueRows, err := s.queries.SearchVenues(ctx, discoverydb.SearchVenuesParams{
		Pattern: "%" + escapeLike(strings.ToLower(term)) + "%", Term: strings.ToLower(term), RowLimit: limit,
	})
	if err != nil {
		return result, err
	}
	for _, row := range venueRows {
		result.Venues = append(result.Venues, VenueResult{ID: row.ID, Name: row.Name, Verified: row.Verified, UpcomingEvents: row.UpcomingEvents})
	}

	if viewer.UserID != "" {
		found, err := s.people.Search(ctx, viewer, term, limit)
		if err != nil {
			return result, err
		}
		result.People = found
	}
	return result, nil
}

// City is a place with events still to come, for the location filter.
type City struct {
	City   string `json:"city"`
	Events int32  `json:"events"`
}

// Cities lists the cities with published events still to come, busiest
// first. One query.
func (s *Service) Cities(ctx context.Context) ([]City, error) {
	rows, err := s.queries.DiscoverCities(ctx)
	if err != nil {
		return nil, err
	}
	cities := make([]City, 0, len(rows))
	for _, row := range rows {
		cities = append(cities, City{City: row.City, Events: row.Events})
	}
	return cities, nil
}
