package events

import (
	"testing"
	"time"
)

var lagos, _ = time.LoadLocation("Africa/Lagos")
var london, _ = time.LoadLocation("Europe/London")

func local(zone *time.Location, y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, zone)
}

func starts(dates []Window, zone *time.Location) []string {
	out := make([]string, len(dates))
	for i, d := range dates {
		out[i] = d.StartsAt.In(zone).Format("Mon 2006-01-02 15:04")
	}
	return out
}

func expect(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) < len(want) {
		t.Fatalf("got %d dates %v, want at least %v", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("date %d = %s, want %s (all: %v)", i, got[i], want[i], got[:len(want)])
		}
	}
}

func TestAOneOffHasOneDate(t *testing.T) {
	first := local(lagos, 2027, 1, 8, 21, 0)
	dates := Dates(first, first.Add(4*time.Hour), Rule{Kind: "none"}, lagos, first.AddDate(1, 0, 0))
	if len(dates) != 1 || !dates[0].StartsAt.Equal(first) {
		t.Fatalf("dates: %v", dates)
	}
}

func TestWeekly(t *testing.T) {
	// Friday 8 January 2027, 9pm to 2am.
	first := local(lagos, 2027, 1, 8, 21, 0)
	last := local(lagos, 2027, 1, 9, 2, 0)
	horizon := first.AddDate(0, 2, 0)

	t.Run("every Friday, overnight", func(t *testing.T) {
		dates := Dates(first, last, Rule{Kind: "weekly", Interval: 1, Days: []int{5}}, lagos, horizon)
		expect(t, starts(dates, lagos), "Fri 2027-01-08 21:00", "Fri 2027-01-15 21:00", "Fri 2027-01-22 21:00")
		if end := dates[1].EndsAt.In(lagos).Format("Mon 15:04"); end != "Sat 02:00" {
			t.Fatalf("an overnight date should end the next morning, got %s", end)
		}
	})

	t.Run("Wednesdays and Fridays, every other week", func(t *testing.T) {
		dates := Dates(first, last, Rule{Kind: "weekly", Interval: 2, Days: []int{3, 5}}, lagos, horizon)
		// The first week's Wednesday is before the first date, so it's skipped.
		expect(t, starts(dates, lagos), "Fri 2027-01-08 21:00", "Wed 2027-01-20 21:00", "Fri 2027-01-22 21:00", "Wed 2027-02-03 21:00")
	})

	t.Run("stops on the until date", func(t *testing.T) {
		until := time.Date(2027, 1, 22, 0, 0, 0, 0, time.UTC)
		dates := Dates(first, last, Rule{Kind: "weekly", Interval: 1, Days: []int{5}, Until: &until}, lagos, horizon)
		if len(dates) != 3 {
			t.Fatalf("until is inclusive: got %v", starts(dates, lagos))
		}
	})
}

func TestMonthly(t *testing.T) {
	first := local(lagos, 2027, 1, 31, 19, 0)
	last := first.Add(3 * time.Hour)
	horizon := first.AddDate(0, 5, 0)

	t.Run("the 31st, clamped in short months", func(t *testing.T) {
		dates := Dates(first, last, Rule{Kind: "monthly_day", Interval: 1, DayOfMonth: 31}, lagos, horizon)
		expect(t, starts(dates, lagos), "Sun 2027-01-31 19:00", "Sun 2027-02-28 19:00", "Wed 2027-03-31 19:00", "Fri 2027-04-30 19:00")
	})

	t.Run("the last Friday, every other month", func(t *testing.T) {
		start := local(lagos, 2027, 1, 29, 20, 0)
		dates := Dates(start, start.Add(time.Hour), Rule{Kind: "monthly_weekday", Interval: 2, Weekday: 5, WeekOfMonth: -1}, lagos, start.AddDate(0, 6, 0))
		expect(t, starts(dates, lagos), "Fri 2027-01-29 20:00", "Fri 2027-03-26 20:00", "Fri 2027-05-28 20:00")
	})

	t.Run("the first Saturday", func(t *testing.T) {
		start := local(lagos, 2027, 1, 2, 12, 0)
		dates := Dates(start, start.Add(time.Hour), Rule{Kind: "monthly_weekday", Interval: 1, Weekday: 6, WeekOfMonth: 1}, lagos, start.AddDate(0, 3, 0))
		expect(t, starts(dates, lagos), "Sat 2027-01-02 12:00", "Sat 2027-02-06 12:00", "Sat 2027-03-06 12:00")
	})
}

func TestLocalTimesHoldThroughClockChanges(t *testing.T) {
	// London moves its clocks on 28 March 2027. A Saturday 8pm event stays at 8pm.
	first := local(london, 2027, 3, 20, 20, 0)
	dates := Dates(first, first.Add(3*time.Hour), Rule{Kind: "weekly", Interval: 1, Days: []int{6}}, london, first.AddDate(0, 0, 15))
	expect(t, starts(dates, london), "Sat 2027-03-20 20:00", "Sat 2027-03-27 20:00", "Sat 2027-04-03 20:00")
	if dates[2].StartsAt.Sub(dates[1].StartsAt) != 7*24*time.Hour-time.Hour {
		t.Fatal("the absolute gap should shrink by the hour the clocks moved")
	}
}

func TestDatesAreCapped(t *testing.T) {
	first := local(lagos, 2027, 1, 1, 9, 0)
	dates := Dates(first, first.Add(time.Hour), Rule{Kind: "weekly", Interval: 1, Days: []int{0, 1, 2, 3, 4, 5, 6}}, lagos, first.AddDate(5, 0, 0))
	if len(dates) != maxOccurrences {
		t.Fatalf("got %d dates, want the cap of %d", len(dates), maxOccurrences)
	}
}

func TestTicketValidity(t *testing.T) {
	date := Window{StartsAt: local(lagos, 2027, 1, 8, 21, 0), EndsAt: local(lagos, 2027, 1, 9, 2, 0)}
	from, until := TicketValidity(date, DefaultDoorOpens)
	if !from.Equal(date.StartsAt.Add(-2*time.Hour)) || !until.Equal(date.EndsAt.Add(8*time.Hour)) {
		t.Fatalf("validity %v to %v", from, until)
	}
	if from, _ := TicketValidity(date, 0); !from.Equal(date.StartsAt) {
		t.Fatalf("with doors at the start: %v", from)
	}
}
