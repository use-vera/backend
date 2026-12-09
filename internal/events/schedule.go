package events

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/use-vera/backend/internal/apierr"
)

// RecurrenceInput is how an event repeats, as the client sends it. Fields
// a kind needs but that are left out are taken from the first date.
type RecurrenceInput struct {
	Kind        string  `json:"kind"`
	Interval    int     `json:"interval"`
	Days        []int   `json:"days"`
	DayOfMonth  *int    `json:"dayOfMonth"`
	WeekOfMonth *int    `json:"weekOfMonth"`
	Weekday     *int    `json:"weekday"`
	Until       *string `json:"until"` // YYYY-MM-DD, in the event's zone
}

// schedule is everything that decides an event's dates.
type schedule struct {
	startsAt, endsAt time.Time
	zone             *time.Location
	zoneName         string
	rule             Rule
}

func (sc schedule) recurring() bool { return sc.rule.Kind != "none" }

// resolveRule checks a recurrence and fills in what the first date implies.
func resolveRule(in *RecurrenceInput, first time.Time) (Rule, error) {
	if in == nil || in.Kind == "" || in.Kind == "none" {
		return Rule{Kind: "none", Interval: 1}, nil
	}
	rule := Rule{Kind: in.Kind, Interval: in.Interval}
	if rule.Interval == 0 {
		rule.Interval = 1
	}
	if rule.Interval < 1 || rule.Interval > 12 {
		return Rule{}, invalid("recurrence.interval", "Repeat every 1 to 12 weeks or months.")
	}
	switch in.Kind {
	case "weekly":
		seen := map[int]bool{}
		for _, day := range in.Days {
			if day < 0 || day > 6 {
				return Rule{}, invalid("recurrence.days", "Days run from 0 (Sunday) to 6 (Saturday).")
			}
			if !seen[day] {
				seen[day] = true
				rule.Days = append(rule.Days, day)
			}
		}
		if len(rule.Days) == 0 {
			rule.Days = []int{int(first.Weekday())}
		}
		slices.Sort(rule.Days)
	case "monthly_day":
		rule.DayOfMonth = first.Day()
		if in.DayOfMonth != nil {
			if *in.DayOfMonth < 1 || *in.DayOfMonth > 31 {
				return Rule{}, invalid("recurrence.dayOfMonth", "Pick a day from 1 to 31.")
			}
			rule.DayOfMonth = *in.DayOfMonth
		}
	case "monthly_weekday":
		rule.Weekday = int(first.Weekday())
		rule.WeekOfMonth = min(4, (first.Day()+6)/7)
		if in.Weekday != nil {
			if *in.Weekday < 0 || *in.Weekday > 6 {
				return Rule{}, invalid("recurrence.weekday", "Days run from 0 (Sunday) to 6 (Saturday).")
			}
			rule.Weekday = *in.Weekday
		}
		if in.WeekOfMonth != nil {
			switch *in.WeekOfMonth {
			case 1, 2, 3, 4, -1:
				rule.WeekOfMonth = *in.WeekOfMonth
			default:
				return Rule{}, invalid("recurrence.weekOfMonth", "Pick the 1st to 4th, or -1 for the last.")
			}
		}
	default:
		return Rule{}, invalid("recurrence.kind", "Pick none, weekly, monthly_day or monthly_weekday.")
	}
	if in.Until != nil && *in.Until != "" {
		until, err := time.Parse(time.DateOnly, *in.Until)
		if err != nil {
			return Rule{}, invalid("recurrence.until", "Send the last day as YYYY-MM-DD.")
		}
		firstDay := time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC)
		if until.Before(firstDay) {
			return Rule{}, invalid("recurrence.until", "The last day can't be before the first date.")
		}
		if until.Sub(firstDay) > maxSeriesSpan {
			return Rule{}, invalid("recurrence.until", "A series can run for up to two years.")
		}
		rule.Until = &until
	}
	return rule, nil
}

// ruleFromStored rebuilds a rule from the event's columns.
func ruleFromStored(kind string, interval int16, days []int16, dayOfMonth, weekOfMonth, weekday *int16, until *time.Time) Rule {
	rule := Rule{Kind: kind, Interval: int(interval), Until: until}
	for _, day := range days {
		rule.Days = append(rule.Days, int(day))
	}
	if dayOfMonth != nil {
		rule.DayOfMonth = int(*dayOfMonth)
	}
	if weekOfMonth != nil {
		rule.WeekOfMonth = int(*weekOfMonth)
	}
	if weekday != nil {
		rule.Weekday = int(*weekday)
	}
	return rule
}

// horizonFor is how far ahead a series has its dates stored.
func horizonFor(first, now time.Time) time.Time {
	if now.After(first) {
		return now.Add(seriesHorizon)
	}
	return first.Add(seriesHorizon)
}

// dates lists the schedule's dates and checks that they make sense.
func (sc schedule) dates(now time.Time) ([]Window, error) {
	dates := Dates(sc.startsAt, sc.endsAt, sc.rule, sc.zone, horizonFor(sc.startsAt, now))
	if len(dates) == 0 {
		return nil, invalid("recurrence", "That pattern never lands on a date. Check the days and the last day.")
	}
	for i := 1; i < len(dates); i++ {
		if dates[i].StartsAt.Before(dates[i-1].EndsAt) {
			return nil, invalid("recurrence", "Each date has to end before the next one starts.")
		}
	}
	return dates, nil
}

// storedDate is a date as the database has it.
type storedDate struct {
	ID       string    `json:"id"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
	Status   string    `json:"status"`
	HasSales bool      `json:"hasSales"`
}

type datePlan struct {
	moved   []storedDate
	dropped []string
	added   []Window
	// seriesEnds is when the last date still on ends.
	seriesEnds time.Time
}

// planDates works out how to move from the stored dates to a new schedule.
//
// Dates that have ended are history and are never touched. A one-off's
// single date is moved to its new time, so the tickets people hold move
// with it. In a series, a date that is still in the schedule (the same day
// in the event's zone) keeps its id and takes the new times, again keeping
// its tickets; a date that falls out of the schedule is removed, which is
// refused if anyone holds a ticket for it: that date has to be called off,
// with refunds, instead.
func planDates(existing []storedDate, next []Window, sc schedule, now time.Time) (datePlan, error) {
	var plan datePlan
	consider := func(end time.Time, scheduled bool) {
		if scheduled && end.After(plan.seriesEnds) {
			plan.seriesEnds = end
		}
	}

	if !sc.recurring() && len(existing) == 1 {
		only := existing[0]
		plan.moved = append(plan.moved, storedDate{ID: only.ID, StartsAt: next[0].StartsAt, EndsAt: next[0].EndsAt})
		plan.seriesEnds = next[0].EndsAt
		return plan, nil
	}

	dayOf := func(t time.Time) string { return t.In(sc.zone).Format(time.DateOnly) }
	upcoming := map[string]storedDate{}
	for _, date := range existing {
		if !date.EndsAt.After(now) {
			consider(date.EndsAt, date.Status == "scheduled")
			continue
		}
		upcoming[dayOf(date.StartsAt)] = date
	}
	for _, window := range next {
		if !window.EndsAt.After(now) {
			continue
		}
		day := dayOf(window.StartsAt)
		if current, ok := upcoming[day]; ok {
			delete(upcoming, day)
			if !current.StartsAt.Equal(window.StartsAt) || !current.EndsAt.Equal(window.EndsAt) {
				plan.moved = append(plan.moved, storedDate{ID: current.ID, StartsAt: window.StartsAt, EndsAt: window.EndsAt})
			}
			consider(window.EndsAt, current.Status == "scheduled")
			continue
		}
		plan.added = append(plan.added, window)
		consider(window.EndsAt, true)
	}
	for _, left := range upcoming {
		if left.HasSales {
			return datePlan{}, apierr.Conflict("DATE_HAS_SALES",
				fmt.Sprintf("People hold tickets for %s, which the new schedule drops. Call that date off instead, so they're refunded.",
					left.StartsAt.In(sc.zone).Format("Mon 2 Jan 2006"))).
				WithDetails(map[string]string{"dateId": left.ID})
		}
		plan.dropped = append(plan.dropped, left.ID)
	}
	if plan.seriesEnds.IsZero() {
		plan.seriesEnds = next[len(next)-1].EndsAt
	}
	return plan, nil
}

type dateRow struct {
	ID       string    `json:"id,omitempty"`
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
}

func encodeDates[T any](rows []T, convert func(T) dateRow) []byte {
	out := make([]dateRow, len(rows))
	for i, row := range rows {
		out[i] = convert(row)
	}
	encoded, _ := json.Marshal(out) // plain structs; can't fail
	return encoded
}

func windowRow(w Window) dateRow { return dateRow{StartsAt: w.StartsAt, EndsAt: w.EndsAt} }
func movedRow(d storedDate) dateRow {
	return dateRow{ID: d.ID, StartsAt: d.StartsAt, EndsAt: d.EndsAt}
}

// storedRule is a rule in the shape of the event's columns.
type storedRule struct {
	kind                          string
	interval                      int16
	days                          []int16
	dayOfMonth, weekOfMonth, wday *int16
	until                         *time.Time
}

func toStored(rule Rule) storedRule {
	small := func(v int) *int16 { n := int16(v); return &n }                                               // #nosec G115 -- values are checked small
	out := storedRule{kind: rule.Kind, interval: int16(rule.Interval), days: []int16{}, until: rule.Until} // #nosec G115
	for _, day := range rule.Days {
		out.days = append(out.days, int16(day)) // #nosec G115 -- 0..6
	}
	switch rule.Kind {
	case "monthly_day":
		out.dayOfMonth = small(rule.DayOfMonth)
	case "monthly_weekday":
		out.weekOfMonth, out.wday = small(rule.WeekOfMonth), small(rule.Weekday)
	}
	return out
}
