package discovery

import (
	"testing"
	"time"
)

var lagos, _ = time.LoadLocation("Africa/Lagos")

func at(day, hour int) time.Time { return time.Date(2027, 1, day, hour, 0, 0, 0, lagos) } // 1 Jan 2027 is a Friday

func TestTonightRunsPastMidnight(t *testing.T) {
	w, _ := windowFor("tonight", "", at(6, 20), lagos) // Wednesday 8pm
	if !w.to.Equal(at(7, 6)) {
		t.Fatalf("tonight ends %v", w.to)
	}
	w, _ = windowFor("tonight", "", at(7, 2), lagos) // 2am is still last night
	if !w.to.Equal(at(7, 6)) {
		t.Fatalf("at 2am tonight ends %v", w.to)
	}
}

func TestWeekend(t *testing.T) {
	for _, now := range []time.Time{at(6, 12), at(8, 22), at(9, 12), at(10, 23)} { // Wed, Fri, Sat, Sun
		w, _ := windowFor("weekend", "", now, lagos)
		if !w.to.Equal(at(11, 0)) {
			t.Fatalf("from %s the weekend ends %v", now.Weekday(), w.to)
		}
		if want := maxTime(at(8, 0), now); !w.from.Equal(want) {
			t.Fatalf("from %s the weekend starts %v, want %v", now.Weekday(), w.from, want)
		}
	}
}

func TestOneDay(t *testing.T) {
	w, err := windowFor("all", "2027-01-15", at(6, 12), lagos)
	if err != nil || !w.from.Equal(at(15, 0)) || !w.to.Equal(at(16, 0)) {
		t.Fatalf("one day: %v to %v (%v)", w.from, w.to, err)
	}
	if _, err := windowFor("", "2026-12-01", at(6, 12), lagos); err == nil {
		t.Fatal("a day in the past should be refused")
	}
	if _, err := windowFor("someday", "", at(6, 12), lagos); err == nil {
		t.Fatal("an unknown when should be refused")
	}
}
