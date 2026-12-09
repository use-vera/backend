package discovery

import (
	"strings"
	"time"
	_ "time/tzdata" // viewer zones must resolve in a bare container

	"github.com/use-vera/backend/internal/apierr"
)

const (
	defaultZone = "Africa/Lagos"
	// How far ahead "anything" looks.
	allAhead = 365 * 24 * time.Hour
	// A night out runs past midnight: "tonight" lasts until this hour.
	nightEndsAt = 6
)

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

// zoneOf reads the viewer's time zone, which decides what "tonight" and
// "this weekend" mean. Lagos when none is sent.
func zoneOf(raw string) (*time.Location, string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		name = defaultZone
	}
	zone, err := time.LoadLocation(name)
	if err != nil || name == "Local" {
		return nil, "", invalid("tz", "That time zone isn't one we know.")
	}
	return zone, name, nil
}

// window is the span of time a list covers. Live means "happening right now".
type window struct {
	from, to time.Time
	live     bool
}

func startOfDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// weekend is this Friday to Sunday, or what's left of it.
func weekend(now time.Time) (time.Time, time.Time) {
	today := startOfDay(now)
	toFriday := (int(time.Friday) - int(now.Weekday()) + 7) % 7
	switch now.Weekday() {
	case time.Saturday:
		toFriday = -1
	case time.Sunday:
		toFriday = -2
	}
	friday := today.AddDate(0, 0, toFriday)
	return friday, friday.AddDate(0, 0, 3)
}

// windowFor turns the "when" filter, or one chosen day, into times.
// when: tonight, now, weekend, week or all (the default).
func windowFor(when, on string, now time.Time, zone *time.Location) (window, error) {
	local := now.In(zone)
	if on != "" {
		day, err := time.ParseInLocation(time.DateOnly, on, zone)
		if err != nil {
			return window{}, invalid("on", "Send a day as YYYY-MM-DD.")
		}
		if day.AddDate(0, 0, 1).Before(startOfDay(local)) || day.After(local.Add(allAhead)) {
			return window{}, invalid("on", "Pick a day from today to a year ahead.")
		}
		return window{from: maxTime(day, now), to: day.AddDate(0, 0, 1)}, nil
	}
	switch when {
	case "", "all":
		return window{from: now, to: now.Add(allAhead)}, nil
	case "now":
		return window{from: now, to: now.Add(time.Second), live: true}, nil
	case "tonight":
		end := startOfDay(local).Add(nightEndsAt * time.Hour)
		if !end.After(local) {
			end = end.AddDate(0, 0, 1)
		}
		return window{from: now, to: end}, nil
	case "weekend":
		from, to := weekend(local)
		return window{from: maxTime(from, now), to: to}, nil
	case "week":
		return window{from: now, to: now.AddDate(0, 0, 7)}, nil
	default:
		return window{}, invalid("when", "when is tonight, now, weekend, week or all.")
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
