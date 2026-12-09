//go:build integration

package events_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/testapp"
)

var lagos, _ = time.LoadLocation("Africa/Lagos")

// nextFriday is a Friday at least a week away, 9pm in Lagos.
func nextFriday() time.Time {
	day := time.Now().In(lagos).AddDate(0, 0, 7)
	for day.Weekday() != time.Friday {
		day = day.AddDate(0, 0, 1)
	}
	return time.Date(day.Year(), day.Month(), day.Day(), 21, 0, 0, 0, lagos)
}

// weekly is a series every Friday 9pm to 2am, for six Fridays.
func weekly(first time.Time) map[string]any {
	body := newEvent()
	body["publish"] = true
	body["startsAt"] = first.UTC().Format(time.RFC3339)
	body["endsAt"] = first.Add(5 * time.Hour).UTC().Format(time.RFC3339)
	body["recurrence"] = map[string]any{"kind": "weekly", "days": []int{5}, "until": first.AddDate(0, 0, 35).Format(time.DateOnly)}
	return body
}

func dates(r testapp.Response) []map[string]any {
	var out []map[string]any
	for _, d := range r.Data["upcomingDates"].([]any) {
		out = append(out, d.(map[string]any))
	}
	return out
}

func localStart(d map[string]any) string {
	at, _ := time.Parse(time.RFC3339, d["startsAt"].(string))
	return at.In(lagos).Format("Mon 2006-01-02 15:04")
}

func TestAWeeklySeriesHasItsOwnDates(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	first := nextFriday()

	created := a.Call("POST", "/events", host.Access, weekly(first)).Expect(t, 201, "")
	id := data(created, "event")["id"].(string)
	all := dates(created)
	if len(all) != 6 {
		t.Fatalf("want 6 Fridays, got %d", len(all))
	}
	for i, d := range all {
		want := first.AddDate(0, 0, 7*i).Format("Mon 2006-01-02 15:04")
		if got := localStart(d); got != want {
			t.Fatalf("date %d is %s, want %s", i, got, want)
		}
	}
	recurrence := created.Data["recurrence"].(map[string]any)
	if recurrence["kind"] != "weekly" || fmt.Sprint(recurrence["days"]) != "[5]" {
		t.Fatalf("recurrence: %v", recurrence)
	}

	// Each date sells on its own: VIP sold out on the first Friday is still
	// on sale on the second.
	vipID := created.Data["tiers"].([]any)[1].(map[string]any)["id"].(string)
	firstDate, secondDate := all[0]["id"].(string), all[1]["id"].(string)
	sell(t, a, vipID, firstDate, 20)

	onFirst := a.Call("GET", "/events/"+id+"?date="+firstDate, "", nil).Expect(t, 200, "")
	onSecond := a.Call("GET", "/events/"+id+"?date="+secondDate, "", nil).Expect(t, 200, "")
	if vip := onFirst.Data["tiers"].([]any)[1].(map[string]any); vip["state"] != "sold_out" || vip["remaining"] != float64(0) {
		t.Fatalf("first Friday's VIP: %v", vip)
	}
	if vip := onSecond.Data["tiers"].([]any)[1].(map[string]any); vip["state"] != "on_sale" || vip["remaining"] != float64(20) {
		t.Fatalf("second Friday's VIP: %v", vip)
	}
	if onSecond.Queries != 1 {
		t.Fatalf("a dated event page took %d queries", onSecond.Queries)
	}

	// A ticket for a date only works for that date: from its start until a
	// few hours after it ends, then it has expired.
	date := data(onFirst, "date")
	validUntil, _ := time.Parse(time.RFC3339, date["ticketsValidUntil"].(string))
	endsAt, _ := time.Parse(time.RFC3339, date["endsAt"].(string))
	nextStart, _ := time.Parse(time.RFC3339, data(onSecond, "date")["startsAt"].(string))
	if !validUntil.Equal(endsAt.Add(8*time.Hour)) || !validUntil.Before(nextStart) {
		t.Fatalf("a first-Friday ticket is valid until %v; the next Friday starts %v", validUntil, nextStart)
	}

	a.Call("GET", "/events/"+id+"?date=00000000-0000-0000-0000-000000000000", "", nil).Expect(t, 404, "DATE_NOT_FOUND")
	other := data(a.Call("POST", "/events", host.Access, weekly(first)).Expect(t, 201, ""), "event")["id"].(string)
	a.Call("GET", "/events/"+other+"?date="+firstDate, "", nil).Expect(t, 404, "DATE_NOT_FOUND")

	// Lists show the next date, not the first one ever.
	a.Call("POST", "/events/"+id+"/save", host.Access, nil).Expect(t, 200, "")
	card := a.Call("GET", "/me/saved-events", host.Access, nil).Expect(t, 200, "").Data["items"].([]any)[0].(map[string]any)
	if card["dateId"] != firstDate || card["repeats"] != true {
		t.Fatalf("card: %v", card)
	}
}

func TestReschedulingASeries(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	first := nextFriday()
	created := a.Call("POST", "/events", host.Access, weekly(first)).Expect(t, 201, "")
	id := data(created, "event")["id"].(string)
	before := dates(created)
	vipID := created.Data["tiers"].([]any)[1].(map[string]any)["id"].(string)
	sell(t, a, vipID, before[1]["id"].(string), 3)

	// 9pm becomes 10pm: every date keeps its id, so tickets move with it.
	later := first.Add(time.Hour)
	moved := a.Call("PATCH", "/events/"+id, host.Access, map[string]any{
		"startsAt": later.UTC().Format(time.RFC3339), "endsAt": later.Add(5 * time.Hour).UTC().Format(time.RFC3339),
	}).Expect(t, 200, "")
	after := dates(moved)
	if len(after) != len(before) {
		t.Fatalf("%d dates became %d", len(before), len(after))
	}
	for i := range after {
		if after[i]["id"] != before[i]["id"] || localStart(after[i])[15:] != "22:00" {
			t.Fatalf("date %d: %v (was %v)", i, after[i], before[i])
		}
	}

	// Moving the series to Saturdays would drop the Friday people hold tickets for.
	saturday := later.AddDate(0, 0, 1)
	a.Call("PATCH", "/events/"+id, host.Access, map[string]any{
		"startsAt": saturday.UTC().Format(time.RFC3339), "endsAt": saturday.Add(5 * time.Hour).UTC().Format(time.RFC3339),
		"recurrence": map[string]any{"kind": "weekly", "days": []int{6}},
	}).Expect(t, 409, "DATE_HAS_SALES")

	// Ending the series early is fine while the dropped dates have no sales.
	shorter := a.Call("PATCH", "/events/"+id, host.Access, map[string]any{
		"recurrence": map[string]any{"kind": "weekly", "days": []int{5}, "until": first.AddDate(0, 0, 14).Format(time.DateOnly)},
	}).Expect(t, 200, "")
	if got := len(dates(shorter)); got != 3 {
		t.Fatalf("want 3 dates after shortening, got %d", got)
	}
	if shorter.Queries > 8 {
		t.Fatalf("rescheduling took %d queries", shorter.Queries)
	}
}

func TestMovingAOneOffKeepsItsTickets(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	body := newEvent()
	body["publish"] = true
	created := a.Call("POST", "/events", host.Access, body).Expect(t, 201, "")
	id := data(created, "event")["id"].(string)
	dateID := data(created, "date")["id"].(string)
	sell(t, a, created.Data["tiers"].([]any)[0].(map[string]any)["id"].(string), dateID, 5)

	// Postponed by a week: the same date, so the same tickets, at a new time.
	moved := a.Call("PATCH", "/events/"+id, host.Access, map[string]any{"startsAt": future(17), "endsAt": future(18)}).Expect(t, 200, "")
	if data(moved, "date")["id"] != dateID {
		t.Fatal("a postponed one-off lost its date, and its tickets with it")
	}
	if remaining := moved.Data["tiers"].([]any)[0].(map[string]any)["remaining"]; remaining != float64(195) {
		t.Fatalf("sales didn't move with the date: %v remaining", remaining)
	}
}

func TestCallingOffOneDate(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	mallory := a.SignUp("Mallory")
	first := nextFriday()
	created := a.Call("POST", "/events", host.Access, weekly(first)).Expect(t, 201, "")
	id := data(created, "event")["id"].(string)
	all := dates(created)
	vipID := created.Data["tiers"].([]any)[1].(map[string]any)["id"].(string)

	a.Call("POST", "/events/"+id+"/dates/"+all[2]["id"].(string)+"/cancel", mallory.Access, nil).Expect(t, 403, "FORBIDDEN")

	a.Call("POST", "/events/"+id+"/dates/"+all[2]["id"].(string)+"/cancel", host.Access, nil).Expect(t, 200, "")
	if got := len(dates(a.Call("GET", "/events/"+id, "", nil).Expect(t, 200, ""))); got != 5 {
		t.Fatalf("a called-off date should leave the list: %d dates", got)
	}
	page := a.Call("GET", "/events/"+id+"?date="+all[2]["id"].(string), "", nil).Expect(t, 200, "")
	if data(page, "date")["status"] != "cancelled" || page.Data["tiers"].([]any)[0].(map[string]any)["state"] != "closed" {
		t.Fatalf("a called-off date can't sell: %v", page.Data["date"])
	}

	// A date people paid for can be called off too: their orders are queued for refunds.
	sell(t, a, vipID, all[3]["id"].(string), 1)
	off := a.Call("POST", "/events/"+id+"/dates/"+all[3]["id"].(string)+"/cancel", host.Access, map[string]any{"reason": "Rain"}).Expect(t, 200, "")
	if off.Data["dates"] != float64(1) {
		t.Fatalf("cancelling a sold date: %v", off.Data)
	}

	// Calling off the last date pulls the series' end in.
	last := all[5]["id"].(string)
	a.Call("POST", "/events/"+id+"/dates/"+last+"/cancel", host.Access, nil).Expect(t, 200, "")
	seriesEnds, _ := time.Parse(time.RFC3339, data(a.Call("GET", "/events/"+id, "", nil).Expect(t, 200, ""), "event")["seriesEndsAt"].(string))
	fifth, _ := time.Parse(time.RFC3339, all[4]["endsAt"].(string))
	if !seriesEnds.Equal(fifth) {
		t.Fatalf("series ends %v, want %v", seriesEnds, fifth)
	}
}

func TestBadPatternsAreRefused(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	first := nextFriday()
	for label, recurrence := range map[string]map[string]any{
		"unknown kind":       {"kind": "daily"},
		"day out of range":   {"kind": "weekly", "days": []int{7}},
		"interval too big":   {"kind": "weekly", "interval": 13},
		"until before start": {"kind": "weekly", "until": first.AddDate(0, 0, -1).Format(time.DateOnly)},
		"until in 3 years":   {"kind": "weekly", "until": first.AddDate(3, 0, 0).Format(time.DateOnly)},
		"5th week":           {"kind": "monthly_weekday", "weekOfMonth": 5},
		"bad until":          {"kind": "weekly", "until": "next year"},
	} {
		body := weekly(first)
		body["recurrence"] = recurrence
		if got := a.Call("POST", "/events", host.Access, body); got.Status != 400 {
			t.Errorf("%s: got %d %s", label, got.Status, got.Code)
		}
	}
	// Dates of one series can't overlap: a two-day event can't repeat daily-ish.
	body := weekly(first)
	body["endsAt"] = first.Add(50 * time.Hour).UTC().Format(time.RFC3339)
	body["recurrence"] = map[string]any{"kind": "weekly", "days": []int{5, 6}}
	a.Call("POST", "/events", host.Access, body).Expect(t, 400, "VALIDATION_FAILED")
}

func TestOpenSeriesAreToppedUp(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	body := weekly(nextFriday())
	body["recurrence"] = map[string]any{"kind": "weekly", "days": []int{5}}
	id := data(a.Call("POST", "/events", host.Access, body).Expect(t, 201, ""), "event")["id"].(string)

	count := func() int {
		var n int
		a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM event_occurrences WHERE event_id = $1", id).Scan(&n)
		return n
	}
	stored := count()
	if stored < 50 {
		t.Fatalf("an open weekly series should store about a year ahead, has %d", stored)
	}

	// Pretend only the first 10 dates were stored, then run the daily job.
	a.Pool.Exec(context.Background(), `
		DELETE FROM event_occurrences WHERE event_id = $1 AND starts_at > (
			SELECT starts_at FROM event_occurrences WHERE event_id = $1 ORDER BY starts_at OFFSET 9 LIMIT 1)`, id)
	a.Pool.Exec(context.Background(), `
		UPDATE events SET occurrences_through = (SELECT max(starts_at) + interval '1 second' FROM event_occurrences WHERE event_id = $1)
		WHERE id = $1`, id)
	if _, err := events.NewService(a.Pool, events.Fees{Bps: 500, FlatKobo: 10000}).ExtendSeries(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The job stores a year from today, so it lands within a couple of
	// Fridays of what creation stored (a year from the first date).
	if got := count(); got < 50 || got > stored {
		t.Fatalf("topped up to %d dates; creation stored %d", got, stored)
	}
	var duplicates int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) - count(DISTINCT starts_at) FROM event_occurrences WHERE event_id = $1", id).Scan(&duplicates)
	if duplicates != 0 {
		t.Fatal("topping up stored a date twice")
	}
}
