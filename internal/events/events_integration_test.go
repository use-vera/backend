//go:build integration

package events_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

func future(days int) string {
	return time.Now().Add(time.Duration(days) * 24 * time.Hour).UTC().Format(time.RFC3339)
}

// newEvent is a valid event body; tests change what they need.
func newEvent() map[string]any {
	return map[string]any{
		"name":       "Lagos Jazz Night",
		"venueName":  "Terra Kulture",
		"address":    "1376 Tiamiyu Savage St, Victoria Island, Lagos",
		"city":       "Lagos",
		"latitude":   6.4281,
		"longitude":  3.4219,
		"startsAt":   future(10),
		"endsAt":     time.Now().Add(10*24*time.Hour + 5*time.Hour).UTC().Format(time.RFC3339),
		"categories": []string{"music", "nightlife"},
		"tiers": []map[string]any{
			{"name": "Regular", "priceKobo": 500000, "quantity": 200},
			{"name": "VIP", "priceKobo": 2000000, "quantity": 20, "description": "Front tables"},
		},
	}
}

// sell records tickets sold for a tier on a date (the first date when
// dateID is empty), the way checkout will.
func sell(t *testing.T, a *testapp.App, tierID, dateID string, count int) {
	t.Helper()
	// The seats, and the paid order they came from, as checkout records them.
	_, err := a.Pool.Exec(context.Background(), `
		WITH target AS (
			SELECT t.id AS tier_id, t.event_id, e.organizer_id,
				COALESCE(NULLIF($2, '')::uuid, (SELECT o.id FROM event_occurrences o WHERE o.event_id = t.event_id ORDER BY o.starts_at LIMIT 1)) AS date_id
			FROM ticket_tiers t JOIN events e ON e.id = t.event_id WHERE t.id = $1
		), seats AS (
			INSERT INTO tier_sales (occurrence_id, tier_id, sold)
			SELECT date_id, tier_id, $3 FROM target
			ON CONFLICT (occurrence_id, tier_id) DO UPDATE SET sold = EXCLUDED.sold
		)
		INSERT INTO orders (buyer_id, event_id, date_id, tier_id, quantity, status, unit_base_kobo, unit_fee_kobo,
			unit_total_kobo, total_kobo, fee_mode, platform_fee_bps, expires_at, paid_at)
		SELECT organizer_id, event_id, date_id, tier_id, least($3, 10), 'paid', 0, 0, 0, 0, 'absorbed', 0, now(), now() FROM target`,
		tierID, dateID, count)
	if err != nil {
		t.Fatal(err)
	}
}

func data(r testapp.Response, keys ...string) map[string]any {
	current := r.Data
	for _, key := range keys {
		current = current[key].(map[string]any)
	}
	return current
}

func TestCreatingAndViewingAnEvent(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	guest := a.SignUp("Guest")

	created := a.Call("POST", "/events", host.Access, newEvent()).Expect(t, 201, "")
	event := data(created, "event")
	id := event["id"].(string)
	if event["status"] != "draft" || event["isPaid"] != true || event["priceFromKobo"] != float64(500000) || event["country"] != "Nigeria" {
		t.Fatalf("unexpected event: %v", event)
	}
	if created.Queries > 8 {
		t.Fatalf("creating an event took %d queries", created.Queries)
	}
	if manage := data(created, "manage"); manage["platformFeeBps"] != float64(500) || manage["capacity"] != float64(220) {
		t.Fatalf("organizer view: %v", manage)
	}
	if venue := data(created, "venue"); venue["name"] != "Terra Kulture" {
		t.Fatalf("venue: %v", venue)
	}

	// A draft doesn't exist for anyone else, signed in or not.
	a.Call("GET", "/events/"+id, guest.Access, nil).Expect(t, 404, "EVENT_NOT_FOUND")
	a.Call("GET", "/events/"+id, "", nil).Expect(t, 404, "EVENT_NOT_FOUND")
	a.Call("POST", "/events/"+id+"/save", guest.Access, nil).Expect(t, 404, "EVENT_NOT_FOUND")

	a.Call("POST", "/events/"+id+"/publish", host.Access, nil).Expect(t, 200, "")

	// Published: one query, for a signed-out visitor too.
	public := a.Call("GET", "/events/"+id, "", nil).Expect(t, 200, "")
	if public.Queries != 1 {
		t.Fatalf("the event page took %d queries; it needs 1", public.Queries)
	}
	if data(public, "viewer")["signedIn"] != false || public.Data["manage"] != nil {
		t.Fatalf("a visitor got the organizer's view: %v", public.Data)
	}
	tiers := public.Data["tiers"].([]any)
	vip := tiers[1].(map[string]any)
	if len(tiers) != 2 || vip["state"] != "on_sale" || vip["remaining"] != float64(20) {
		t.Fatalf("tiers: %v", tiers)
	}
	if _, leaked := vip["sold"]; leaked {
		t.Fatal("sales figures leaked to a visitor")
	}
	categories := public.Data["categories"].([]any)
	if len(categories) != 2 || categories[0].(map[string]any)["slug"] != "music" {
		t.Fatalf("categories: %v", categories)
	}

	// A bad token is refused rather than treated as signed out.
	a.Call("GET", "/events/"+id, "not-a-token", nil).Expect(t, 401, "UNAUTHORIZED")
	a.Call("GET", "/events/not-an-id", "", nil).Expect(t, 404, "EVENT_NOT_FOUND")
}

func TestEventInputIsChecked(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")

	cases := map[string]func(body map[string]any){
		"ends before it starts": func(b map[string]any) { b["endsAt"] = future(9) },
		"runs over a month":     func(b map[string]any) { b["endsAt"] = future(60) },
		"no tickets":            func(b map[string]any) { b["tiers"] = []map[string]any{} },
		"free and paid mixed": func(b map[string]any) {
			b["tiers"] = []map[string]any{{"name": "Free", "priceKobo": 0, "quantity": 5}, {"name": "Paid", "priceKobo": 100000, "quantity": 5}}
		},
		"two tiers, one name": func(b map[string]any) {
			b["tiers"] = []map[string]any{{"name": "VIP", "priceKobo": 100000, "quantity": 5}, {"name": "vip", "priceKobo": 100000, "quantity": 5}}
		},
		"price in kobo fractions": func(b map[string]any) {
			b["tiers"] = []map[string]any{{"name": "A", "priceKobo": 100050, "quantity": 5}}
		},
		"too many tickets": func(b map[string]any) {
			b["tiers"] = []map[string]any{{"name": "A", "priceKobo": 0, "quantity": 200001}}
		},
		"poster on another server": func(b map[string]any) { b["imageUrl"] = "https://evil.example/p.png" },
		"unknown time zone":        func(b map[string]any) { b["timezone"] = "Mars/Olympus" },
		"null island":              func(b map[string]any) { b["latitude"], b["longitude"] = 0.0, 0.0 },
		"unknown category":         func(b map[string]any) { b["categories"] = []string{"music", "underwater-basket-weaving"} },
		"a new tier with an id": func(b map[string]any) {
			b["tiers"] = []map[string]any{{"id": "11111111-1111-1111-1111-111111111111", "name": "A", "priceKobo": 0, "quantity": 5}}
		},
	}
	for label, change := range cases {
		body := newEvent()
		change(body)
		if got := a.Call("POST", "/events", host.Access, body); got.Status != 400 {
			t.Errorf("%s: got %d %s", label, got.Status, got.Code)
		}
	}

	// The fee is the server's to set.
	body := newEvent()
	body["platformFeeBps"] = 0
	a.Call("POST", "/events", host.Access, body).Expect(t, 400, "UNKNOWN_FIELD")

	// Publishing an event that has already ended is refused.
	past := newEvent()
	past["startsAt"] = time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	past["endsAt"] = time.Now().Add(-47 * time.Hour).UTC().Format(time.RFC3339)
	past["publish"] = true
	a.Call("POST", "/events", host.Access, past).Expect(t, 400, "EVENT_IN_PAST")
}

func TestOnlyTheOrganizerManagesAnEvent(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	mallory := a.SignUp("Mallory")
	body := newEvent()
	body["publish"] = true
	id := data(a.Call("POST", "/events", host.Access, body).Expect(t, 201, ""), "event")["id"].(string)

	a.Call("PATCH", "/events/"+id, mallory.Access, map[string]any{"name": "Mine now"}).Expect(t, 403, "FORBIDDEN")
	a.Call("DELETE", "/events/"+id, mallory.Access, nil).Expect(t, 403, "FORBIDDEN")
	a.Call("GET", "/events/"+id+"/staff", mallory.Access, nil).Expect(t, 403, "FORBIDDEN")
	a.Call("POST", "/events/"+id+"/staff", mallory.Access, map[string]any{"userId": mallory.UserID}).Expect(t, 403, "FORBIDDEN")

	page := a.Call("GET", "/events/"+id, host.Access, nil).Expect(t, 200, "")
	if data(page, "event")["name"] != "Lagos Jazz Night" {
		t.Fatal("Mallory changed the event")
	}
}

func TestEditingAnEvent(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	created := a.Call("POST", "/events", host.Access, newEvent()).Expect(t, 201, "")
	id := data(created, "event")["id"].(string)
	tiers := created.Data["tiers"].([]any)
	regularID := tiers[0].(map[string]any)["id"].(string)
	vipID := tiers[1].(map[string]any)["id"].(string)

	// Rename VIP, drop Regular, and add a new tier called Regular: one edit.
	edited := a.Call("PATCH", "/events/"+id, host.Access, map[string]any{
		"name":       "Lagos Jazz Night II",
		"categories": []string{"music"},
		"tiers": []map[string]any{
			{"id": vipID, "name": "Regular", "priceKobo": 300000, "quantity": 50},
			{"name": "VIP", "priceKobo": 1000000, "quantity": 10},
		},
	}).Expect(t, 200, "")
	if data(edited, "event")["name"] != "Lagos Jazz Night II" || data(edited, "event")["priceFromKobo"] != float64(300000) {
		t.Fatalf("edit not applied: %v", edited.Data["event"])
	}
	if len(edited.Data["categories"].([]any)) != 1 {
		t.Fatal("categories not replaced")
	}
	next := edited.Data["tiers"].([]any)
	if len(next) != 2 || next[0].(map[string]any)["id"] != vipID || next[0].(map[string]any)["name"] != "Regular" {
		t.Fatalf("tiers: %v", next)
	}

	// The heaviest edit there is (new place, tiers and categories) stays in budget.
	heavy := a.Call("PATCH", "/events/"+id, host.Access, map[string]any{
		"venueName": "Muson Centre", "latitude": 6.4474, "longitude": 3.4012, "address": "8/9 Marina, Onikan, Lagos",
		"categories": []string{"music", "arts-culture"},
		"tiers": []map[string]any{
			{"id": vipID, "name": "Regular", "priceKobo": 300000, "quantity": 50},
			{"name": "VIP", "priceKobo": 1000000, "quantity": 10},
		},
	}).Expect(t, 200, "")
	if heavy.Queries > 8 {
		t.Fatalf("a full edit took %d queries; the write budget is 8", heavy.Queries)
	}
	if data(heavy, "venue")["name"] != "Muson Centre" {
		t.Fatal("venue not moved")
	}

	// Leaving fields out keeps them.
	kept := a.Call("PATCH", "/events/"+id, host.Access, map[string]any{"description": "Bring friends."}).Expect(t, 200, "")
	if data(kept, "event")["name"] != "Lagos Jazz Night II" || len(kept.Data["tiers"].([]any)) != 2 {
		t.Fatal("an edit without tiers changed them")
	}

	// Another event's tier can't be pulled in.
	other := data(a.Call("POST", "/events", host.Access, newEvent()).Expect(t, 201, ""), "event")["id"].(string)
	a.Call("PATCH", "/events/"+other, host.Access, map[string]any{
		"tiers": []map[string]any{{"id": vipID, "name": "Stolen", "priceKobo": 100000, "quantity": 5}},
	}).Expect(t, 400, "VALIDATION_FAILED")
	_ = regularID

	// Once tickets are sold, a tier can't shrink below its sales or vanish,
	// and the event can't go free.
	sell(t, a, vipID, "", 8)
	a.Call("PATCH", "/events/"+id, host.Access, map[string]any{
		"tiers": []map[string]any{{"id": vipID, "name": "Regular", "priceKobo": 300000, "quantity": 5}},
	}).Expect(t, 409, "TIER_HAS_SALES")
	a.Call("PATCH", "/events/"+id, host.Access, map[string]any{
		"tiers": []map[string]any{{"name": "Something else", "priceKobo": 300000, "quantity": 5}},
	}).Expect(t, 409, "TIER_HAS_SALES")
	a.Call("PATCH", "/events/"+id, host.Access, map[string]any{
		"tiers": []map[string]any{{"id": vipID, "name": "Regular", "priceKobo": 0, "quantity": 50}},
	}).Expect(t, 409, "TICKETS_SOLD")
	a.Call("DELETE", "/events/"+id, host.Access, nil).Expect(t, 409, "TICKETS_SOLD")
	// Nor, once live, can it go back to draft: people hold its tickets.
	a.Call("POST", "/events/"+id+"/publish", host.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/events/"+id+"/unpublish", host.Access, nil).Expect(t, 409, "TICKETS_SOLD")

	// One without sales can go back to draft, out of everyone else's sight, and live again.
	a.Call("POST", "/events/"+other+"/publish", host.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/events/"+other+"/unpublish", a.SignUp("Stranger").Access, nil).Expect(t, 403, "FORBIDDEN")
	if back := data(a.Call("POST", "/events/"+other+"/unpublish", host.Access, nil).Expect(t, 200, ""), "event"); back["status"] != "draft" {
		t.Fatalf("unpublished: %v", back["status"])
	}
	a.Call("GET", "/events/"+other, "", nil).Expect(t, 404, "EVENT_NOT_FOUND")
	a.Call("POST", "/events/"+other+"/publish", host.Access, nil).Expect(t, 200, "")

	// An event without sales can be deleted.
	a.Call("DELETE", "/events/"+other, host.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/events/"+other, host.Access, nil).Expect(t, 404, "EVENT_NOT_FOUND")

	// The edit trail is audited.
	var edits int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM audit_log WHERE subject_id = $1 AND action = 'event.updated'", id).Scan(&edits)
	if edits != 3 {
		t.Fatalf("audited %d edits, want 3", edits)
	}
}

func TestDoorStaff(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	door := a.SignUp("Door Person")
	blocker := a.SignUp("Blocker")
	id := data(a.Call("POST", "/events", host.Access, newEvent()).Expect(t, 201, ""), "event")["id"].(string)

	staff := a.Call("POST", "/events/"+id+"/staff", host.Access, map[string]any{"userId": door.UserID}).Expect(t, 200, "")
	if items := staff.Data["items"].([]any); len(items) != 1 || items[0].(map[string]any)["role"] != "door" {
		t.Fatalf("staff: %v", items)
	}
	// Adding twice is fine.
	a.Call("POST", "/events/"+id+"/staff", host.Access, map[string]any{"userId": door.UserID}).Expect(t, 200, "")

	// A draft is the host's alone, even from their staff.
	a.Call("GET", "/events/"+id, door.Access, nil).Expect(t, 404, "EVENT_NOT_FOUND")
	if items := a.Call("GET", "/me/hosting", door.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(items) != 0 {
		t.Fatalf("a draft showed in staff's hosting list: %v", items)
	}
	a.Call("POST", "/events/"+id+"/publish", host.Access, nil).Expect(t, 200, "")

	// Published, staff see it and know their role, but can't manage it.
	page := a.Call("GET", "/events/"+id, door.Access, nil).Expect(t, 200, "")
	if data(page, "viewer")["role"] != "staff" || page.Data["manage"] != nil {
		t.Fatalf("staff view: %v", page.Data["viewer"])
	}
	a.Call("PATCH", "/events/"+id, door.Access, map[string]any{"name": "x"}).Expect(t, 403, "FORBIDDEN")
	hosting := a.Call("GET", "/me/hosting", door.Access, nil).Expect(t, 200, "")
	if items := hosting.Data["items"].([]any); len(items) != 1 || items[0].(map[string]any)["role"] != "staff" || items[0].(map[string]any)["sold"] != nil {
		t.Fatalf("staff's hosting list (no sales figures): %v", items)
	}
	// The organizer's list carries the shown date's sales and capacity.
	if items := a.Call("GET", "/me/hosting", host.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(items) != 1 ||
		items[0].(map[string]any)["sold"] != float64(0) || items[0].(map[string]any)["capacity"].(float64) < 1 {
		t.Fatalf("the organizer's hosting list: %v", items)
	}

	// Nobody who has blocked the organizer can be made to work their door.
	a.Call("POST", "/people/"+host.UserID+"/block", blocker.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/events/"+id+"/staff", host.Access, map[string]any{"userId": blocker.UserID}).Expect(t, 404, "USER_NOT_FOUND")
	a.Call("POST", "/events/"+id+"/staff", host.Access, map[string]any{"userId": host.UserID}).Expect(t, 400, "STAFF_SELF")

	removed := a.Call("DELETE", "/events/"+id+"/staff/"+door.UserID, host.Access, nil).Expect(t, 200, "")
	if len(removed.Data["items"].([]any)) != 0 {
		t.Fatal("staff not removed")
	}
	if page := a.Call("GET", "/events/"+id, door.Access, nil).Expect(t, 200, ""); data(page, "viewer")["role"] != "guest" {
		t.Fatalf("removed staff still has a role: %v", page.Data["viewer"])
	}
}

func TestSavingEvents(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	var ids []string
	for i := 0; i < 3; i++ {
		body := newEvent()
		body["publish"] = true
		body["name"] = "Night " + strings.Repeat("I", i+1)
		ids = append(ids, data(a.Call("POST", "/events", host.Access, body).Expect(t, 201, ""), "event")["id"].(string))
	}

	for _, id := range ids {
		state := a.Call("POST", "/events/"+id+"/save", fan.Access, nil).Expect(t, 200, "")
		if state.Data["saved"] != true || state.Data["savedCount"] != float64(1) {
			t.Fatalf("save: %v", state.Data)
		}
	}
	// Saving twice counts once.
	if again := a.Call("POST", "/events/"+ids[0]+"/save", fan.Access, nil).Expect(t, 200, ""); again.Data["savedCount"] != float64(1) {
		t.Fatal("double save counted twice")
	}
	page := a.Call("GET", "/events/"+ids[0], fan.Access, nil).Expect(t, 200, "")
	if data(page, "viewer")["saved"] != true {
		t.Fatal("the page should show it's saved")
	}

	first := a.Call("GET", "/me/saved-events?limit=2", fan.Access, nil).Expect(t, 200, "")
	items := first.Data["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["name"] != "Night III" || first.Queries != 1 {
		t.Fatalf("saved page 1: %v (%d queries)", items, first.Queries)
	}
	second := a.Call("GET", "/me/saved-events?limit=2&cursor="+first.Data["nextCursor"].(string), fan.Access, nil).Expect(t, 200, "")
	if items := second.Data["items"].([]any); len(items) != 1 || second.Data["nextCursor"] != nil {
		t.Fatalf("saved page 2: %v", second.Data)
	}

	// Past saves are listed apart from those still to come.
	if past := a.Call("GET", "/me/saved-events?when=past", fan.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(past) != 0 {
		t.Fatalf("past saves: %v", past)
	}
	a.Call("GET", "/me/saved-events?when=soon", fan.Access, nil).Expect(t, 400, "VALIDATION_FAILED")

	unsaved := a.Call("DELETE", "/events/"+ids[0]+"/save", fan.Access, nil).Expect(t, 200, "")
	if unsaved.Data["saved"] != false || unsaved.Data["savedCount"] != float64(0) {
		t.Fatalf("unsave: %v", unsaved.Data)
	}
}

func TestHostsCantDeleteTheirAccountWithUpcomingEvents(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	body := newEvent()
	body["publish"] = true
	a.Call("POST", "/events", host.Access, body).Expect(t, 201, "")

	check := a.Call("GET", "/me/deletion", host.Access, nil).Expect(t, 200, "")
	blockers := check.Data["blockers"].([]any)
	if check.Data["canDelete"] != false || len(blockers) != 1 || blockers[0].(map[string]any)["code"] != "HOSTING" {
		t.Fatalf("deletion check: %v", check.Data)
	}
	a.Call("POST", "/me/deletion/code", host.Access, nil).Expect(t, 409, "DELETION_BLOCKED")
}

func TestCategoriesArePublic(t *testing.T) {
	a := testapp.New(t)
	listed := a.Call("GET", "/categories", "", nil).Expect(t, 200, "")
	if items := listed.Data["items"].([]any); len(items) < 10 || items[0].(map[string]any)["slug"] != "music" {
		t.Fatalf("categories: %v", items)
	}
}
