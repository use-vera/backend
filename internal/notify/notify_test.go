package notify

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestReminderWordingFollowsTheCalendar(t *testing.T) {
	lagos, _ := time.LoadLocation("Africa/Lagos")
	start := time.Date(2026, 12, 12, 20, 0, 0, 0, lagos) // Saturday 8 PM
	for _, tc := range []struct {
		now  time.Time
		want string
	}{
		{start.Add(-25 * time.Minute), "It starts in 25 minutes, at 8:00 PM."},
		{start.Add(-62 * time.Minute), "It starts in an hour, at 8:00 PM."},
		{start.Add(-3 * time.Hour), "It starts in 3 hours, at 8:00 PM."},
		{time.Date(2026, 12, 12, 7, 0, 0, 0, lagos), "It's today at 8:00 PM."},
		{start.Add(-24 * time.Hour), "It's tomorrow at 8:00 PM."},
		// 47 hours before is two calendar days out, not "tomorrow".
		{start.Add(-47 * time.Hour), "It's on Saturday 12 December at 8:00 PM."},
	} {
		if got := reminderBody(tc.now, start, "Africa/Lagos"); got != tc.want {
			t.Errorf("%v before: got %q, want %q", start.Sub(tc.now), got, tc.want)
		}
	}
	// An unknown zone falls back to UTC instead of failing.
	if got := reminderBody(start.Add(-3*time.Hour), start, "Nowhere/Else"); got != "It starts in 3 hours, at 7:00 PM." {
		t.Errorf("unknown zone: %q", got)
	}
}

func TestClipKeepsWithinLimitsAtARuneBoundary(t *testing.T) {
	if got := clip("  short  ", 10); got != "short" {
		t.Errorf("short: %q", got)
	}
	long := strings.Repeat("é", 130)
	got := clip(long, maxTitle)
	if utf8.RuneCountInString(got) > maxTitle || !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Errorf("long: %d runes, valid %v", utf8.RuneCountInString(got), utf8.ValidString(got))
	}
}
