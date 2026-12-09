package events

import (
	"slices"
	"time"
)

// How far ahead an open-ended series has its dates stored. A daily job
// moves the horizon forward, so a weekly event never runs out of dates.
const (
	seriesHorizon    = 365 * 24 * time.Hour
	maxSeriesSpan    = 2 * 365 * 24 * time.Hour // the furthest "until" can be
	maxOccurrences   = 400
	checkInLateGrace = 8 * time.Hour // the door stays open this long after a date ends
	// DefaultDoorOpens is how long before a date starts its door opens,
	// unless the organizer sets otherwise.
	DefaultDoorOpens = 2 * time.Hour
)

// Rule is how an event repeats. All of it is read in the event's own time
// zone: "every Friday at 9pm" stays 9pm in Lagos through any clock change,
// and doesn't depend on where the server runs.
type Rule struct {
	Kind        string     `json:"kind"` // none, weekly, monthly_day, monthly_weekday
	Interval    int        `json:"interval"`
	Days        []int      `json:"days,omitempty"`        // weekly: 0 = Sunday
	DayOfMonth  int        `json:"dayOfMonth,omitempty"`  // monthly_day: 1-31, clamped to short months
	WeekOfMonth int        `json:"weekOfMonth,omitempty"` // monthly_weekday: 1-4, or -1 for the last
	Weekday     int        `json:"weekday"`               // monthly_weekday: 0 = Sunday
	Until       *time.Time `json:"until,omitempty"`       // last day a date may fall on (a date, read in the event's zone)
}

// Window is one date of an event.
type Window struct {
	StartsAt time.Time
	EndsAt   time.Time
}

// TicketValidity is when a ticket for a date works at the door: from when
// the door opens (doorOpens before the start, set per event) until a while
// after it ends. Outside that, the ticket is refused at the door; after it,
// the ticket has expired and can't be used on another date of the series.
func TicketValidity(date Window, doorOpens time.Duration) (validFrom, validUntil time.Time) {
	return date.StartsAt.Add(-doorOpens), date.EndsAt.Add(checkInLateGrace)
}

// localDate is a calendar day in the event's zone.
type localDate struct {
	year  int
	month time.Month
	day   int
}

func dateOf(t time.Time) localDate {
	y, m, d := t.Date()
	return localDate{y, m, d}
}

func (d localDate) before(other localDate) bool {
	return d.year < other.year ||
		(d.year == other.year && (d.month < other.month || (d.month == other.month && d.day < other.day)))
}

func daysIn(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// nthWeekday is the nth (or last, for -1) weekday of a month, or false if
// the month has no such day.
func nthWeekday(year int, month time.Month, weekday, nth int) (int, bool) {
	if nth == -1 {
		last := daysIn(year, month)
		offset := (int(time.Date(year, month, last, 0, 0, 0, 0, time.UTC).Weekday()) - weekday + 7) % 7
		return last - offset, true
	}
	first := int(time.Date(year, month, 1, 0, 0, 0, 0, time.UTC).Weekday())
	day := 1 + (weekday-first+7)%7 + (nth-1)*7
	return day, day <= daysIn(year, month)
}

// Dates lists an event's dates from its first start up to (not including)
// horizon, capped at maxOccurrences. first and last are the template: the
// first date's start and end. Each date keeps the same local start and end
// times, so an event from 10pm to 4am stays 10pm to 4am on every date.
func Dates(first, last time.Time, rule Rule, zone *time.Location, horizon time.Time) []Window {
	start := first.In(zone)
	end := last.In(zone)
	if rule.Kind == "" || rule.Kind == "none" {
		return []Window{{StartsAt: first, EndsAt: last}}
	}

	startDate := dateOf(start)
	// The end may fall on a later day than the start (overnight events).
	spanDays := int(time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC).
		Sub(time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)).Hours() / 24)

	at := func(d localDate) Window {
		s := time.Date(d.year, d.month, d.day, start.Hour(), start.Minute(), start.Second(), 0, zone)
		e := time.Date(d.year, d.month, d.day+spanDays, end.Hour(), end.Minute(), end.Second(), 0, zone)
		return Window{StartsAt: s.UTC(), EndsAt: e.UTC()}
	}

	var until *localDate
	if rule.Until != nil {
		u := localDate{rule.Until.Year(), rule.Until.Month(), rule.Until.Day()}
		until = &u
	}
	interval := max(rule.Interval, 1)
	var dates []Window
	add := func(d localDate) bool {
		if d.before(startDate) {
			return true
		}
		if until != nil && until.before(d) {
			return false
		}
		w := at(d)
		if !w.StartsAt.Before(horizon) || len(dates) >= maxOccurrences {
			return false
		}
		dates = append(dates, w)
		return true
	}

	switch rule.Kind {
	case "weekly":
		days := slices.Clone(rule.Days)
		slices.Sort(days)
		if len(days) == 0 {
			return dates
		}
		// Weeks run Sunday to Saturday; every interval-th week from the first.
		weekStart := time.Date(start.Year(), start.Month(), start.Day()-int(start.Weekday()), 0, 0, 0, 0, time.UTC)
		for week := 0; ; week += interval {
			for _, weekday := range days {
				day := weekStart.AddDate(0, 0, week*7+weekday)
				if !add(localDate{day.Year(), day.Month(), day.Day()}) {
					return dates
				}
			}
		}
	case "monthly_day", "monthly_weekday":
		for month := 0; ; month += interval {
			m := time.Date(start.Year(), start.Month()+time.Month(month), 1, 0, 0, 0, 0, time.UTC)
			var day int
			if rule.Kind == "monthly_day" {
				day = min(rule.DayOfMonth, daysIn(m.Year(), m.Month()))
			} else {
				found, ok := nthWeekday(m.Year(), m.Month(), rule.Weekday, rule.WeekOfMonth)
				if !ok {
					continue
				}
				day = found
			}
			if !add(localDate{m.Year(), m.Month(), day}) {
				return dates
			}
			// A rule that never lands on a date can't loop forever.
			if month > 12*30 {
				return dates
			}
		}
	}
	return dates
}

// DoorStaysOpen is how long after a date ends its door stays open.
func DoorStaysOpen() time.Duration { return checkInLateGrace }

// Minutes turns a stored door-opening time into a duration.
func Minutes(m int32) time.Duration { return time.Duration(m) * time.Minute }
