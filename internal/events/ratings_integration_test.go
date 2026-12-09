//go:build integration

package events_test

import (
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

// pastSeries is a weekly event whose first two Fridays have been and gone,
// with more to come, so it can be live and have dates to rate.
func pastSeries(t *testing.T, a *testapp.App, host testapp.SignedIn) (eventID, pastDate, futureDate string) {
	t.Helper()
	first := nextFriday().AddDate(0, 0, -21)
	body := weekly(first)
	body["recurrence"] = map[string]any{"kind": "weekly", "days": []int{5}, "until": first.AddDate(0, 0, 42).Format(time.DateOnly)}
	created := a.Call("POST", "/events", host.Access, body).Expect(t, 201, "")
	eventID = data(created, "event")["id"].(string)
	var past, future string
	a.Pool.QueryRow(t.Context(), "SELECT id FROM event_occurrences WHERE event_id = $1 AND ends_at < now() ORDER BY starts_at LIMIT 1", eventID).Scan(&past)
	a.Pool.QueryRow(t.Context(), "SELECT id FROM event_occurrences WHERE event_id = $1 AND starts_at > now() ORDER BY starts_at LIMIT 1", eventID).Scan(&future)
	return eventID, past, future
}

func TestRatingAnEvent(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	ada := a.SignUp("Ada")
	bola := a.SignUp("Bola")
	id, past, future := pastSeries(t, a, host)

	// Nobody can rate an event they didn't go to.
	a.Call("PUT", "/events/"+id+"/rating", ada.Access, map[string]any{"rating": 5}).Expect(t, 403, "FORBIDDEN")
	// Or a date that hasn't happened yet.
	a.Attend(ada.UserID, id, future)
	a.Call("PUT", "/events/"+id+"/rating", ada.Access, map[string]any{"rating": 5}).Expect(t, 403, "FORBIDDEN")
	// Nor their own event.
	a.Attend(host.UserID, id, past)
	a.Call("PUT", "/events/"+id+"/rating", host.Access, map[string]any{"rating": 5}).Expect(t, 403, "FORBIDDEN")

	a.Attend(ada.UserID, id, past)
	a.Attend(bola.UserID, id, past)
	a.Call("PUT", "/events/"+id+"/rating", ada.Access, map[string]any{"rating": 5, "review": "Best night of the year."}).Expect(t, 200, "")
	a.Call("PUT", "/events/"+id+"/rating", bola.Access, map[string]any{"rating": 2}).Expect(t, 200, "")
	// Rating again replaces, it doesn't add.
	a.Call("PUT", "/events/"+id+"/rating", bola.Access, map[string]any{"rating": 4, "review": "Good, long queue."}).Expect(t, 200, "")

	page := a.Call("GET", "/events/"+id, ada.Access, nil).Expect(t, 200, "")
	ratings := data(page, "ratings")
	if ratings["count"] != float64(2) || ratings["average"] != 4.5 || len(ratings["recent"].([]any)) != 2 {
		t.Fatalf("ratings: %v", ratings)
	}
	if mine := data(page, "viewer", "myRating"); mine["rating"] != float64(5) {
		t.Fatalf("my rating: %v", mine)
	}
	if page.Queries != 1 {
		t.Fatalf("the event page took %d queries with ratings", page.Queries)
	}

	reviews := a.Call("GET", "/events/"+id+"/reviews?limit=1", "", nil).Expect(t, 200, "")
	if len(reviews.Data["items"].([]any)) != 1 || reviews.Data["nextCursor"] == nil {
		t.Fatalf("reviews: %v", reviews.Data)
	}

	for label, body := range map[string]map[string]any{
		"no stars":    {"rating": 0},
		"six stars":   {"rating": 6},
		"long review": {"rating": 3, "review": string(make([]byte, 601))},
		"extra field": {"rating": 3, "dateId": past},
	} {
		if got := a.Call("PUT", "/events/"+id+"/rating", ada.Access, body); got.Status != 400 {
			t.Errorf("%s: got %d %s", label, got.Status, got.Code)
		}
	}

	a.Call("DELETE", "/events/"+id+"/rating", bola.Access, nil).Expect(t, 200, "")
	if ratings := data(a.Call("GET", "/events/"+id, "", nil).Expect(t, 200, ""), "ratings"); ratings["count"] != float64(1) || ratings["average"] != float64(5) {
		t.Fatalf("after deleting: %v", ratings)
	}
}

func TestReminders(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	body := newEvent()
	body["publish"] = true
	id := data(a.Call("POST", "/events", host.Access, body).Expect(t, 201, ""), "event")["id"].(string)

	// The defaults until someone changes them.
	if reminder := data(a.Call("GET", "/events/"+id, fan.Access, nil).Expect(t, 200, ""), "viewer", "reminder"); reminder["enabled"] != true {
		t.Fatalf("default reminder: %v", reminder)
	}
	set := a.Call("PUT", "/events/"+id+"/reminder", fan.Access, map[string]any{"enabled": true, "offsetsMinutes": []int{30, 1440, 30}}).Expect(t, 200, "")
	if got := set.Data["reminder"].(map[string]any)["offsetsMinutes"].([]any); len(got) != 2 || got[0] != float64(1440) {
		t.Fatalf("offsets should be deduplicated, largest first: %v", got)
	}
	a.Call("PUT", "/events/"+id+"/reminder", fan.Access, map[string]any{"enabled": true, "offsetsMinutes": []int{1}}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("PUT", "/events/"+id+"/reminder", fan.Access, map[string]any{"enabled": true, "offsetsMinutes": []int{}}).Expect(t, 400, "VALIDATION_FAILED")

	draft := data(a.Call("POST", "/events", host.Access, newEvent()).Expect(t, 201, ""), "event")["id"].(string)
	a.Call("PUT", "/events/"+draft+"/reminder", fan.Access, map[string]any{"enabled": true, "offsetsMinutes": []int{60}}).Expect(t, 404, "EVENT_NOT_FOUND")
}
