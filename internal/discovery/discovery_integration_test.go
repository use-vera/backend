//go:build integration

package discovery_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

var lagos, _ = time.LoadLocation("Africa/Lagos")

// world is a made-up city per test, so events from other runs stay out.
type world struct {
	t    *testing.T
	a    *testapp.App
	city string
	lat  float64
	lng  float64
}

func newWorld(t *testing.T) *world {
	// A spot in northern Nigeria that only this test uses.
	return &world{t: t, a: testapp.New(t), city: fmt.Sprintf("Testville %d", rand.IntN(1_000_000_000)),
		lat: 10 + rand.Float64()*2, lng: 7 + rand.Float64()*2}
}

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// friday is a Friday 9pm Lagos, at least a week away.
func friday() time.Time {
	day := time.Now().In(lagos).AddDate(0, 0, 7)
	for day.Weekday() != time.Friday {
		day = day.AddDate(0, 0, 1)
	}
	return time.Date(day.Year(), day.Month(), day.Day(), 21, 0, 0, 0, lagos)
}

type spec struct {
	name       string
	start      time.Time
	hours      int
	price      int64
	categories []string
	weekly     bool
	draft      bool
	dLat, dLng float64 // offset from the city centre, in degrees
}

func (w *world) event(host testapp.SignedIn, s spec) (eventID, dateID string) {
	w.t.Helper()
	hours := s.hours
	if hours == 0 {
		hours = 4
	}
	body := map[string]any{
		"name": s.name, "address": "1 Test Street", "city": w.city, "venueName": "Hall " + s.name,
		"latitude": w.lat + s.dLat, "longitude": w.lng + s.dLng,
		"startsAt": iso(s.start), "endsAt": iso(s.start.Add(time.Duration(hours) * time.Hour)),
		"tiers":   []map[string]any{{"name": "Entry", "priceKobo": s.price, "quantity": 10}},
		"publish": !s.draft,
	}
	if s.categories != nil {
		body["categories"] = s.categories
	}
	if s.weekly {
		body["recurrence"] = map[string]any{"kind": "weekly", "until": s.start.AddDate(0, 0, 28).Format(time.DateOnly)}
	}
	created := w.a.Call("POST", "/events", host.Access, body).Expect(w.t, 201, "")
	return created.Data["event"].(map[string]any)["id"].(string), created.Data["date"].(map[string]any)["id"].(string)
}

func names(items []any) string {
	var out []string
	for _, item := range items {
		out = append(out, item.(map[string]any)["name"].(string))
	}
	return strings.Join(out, ", ")
}

func (w *world) discover(token string, query url.Values) testapp.Response {
	w.t.Helper()
	query.Set("city", w.city)
	return w.a.Call("GET", "/discover?"+query.Encode(), token, nil).Expect(w.t, 200, "")
}

func TestDiscoverListsEachEventOnceAtItsDate(t *testing.T) {
	w := newWorld(t)
	host := w.a.SignUp("Host")
	fri := friday()
	w.event(host, spec{name: "Rooftop Fridays", start: fri, price: 500000, weekly: true, categories: []string{"nightlife"}})
	w.event(host, spec{name: "Free Jazz", start: fri.AddDate(0, 0, 2), price: 0, categories: []string{"music"}})
	w.event(host, spec{name: "Comedy Night", start: fri.AddDate(0, 0, 3), price: 300000, categories: []string{"comedy"}})
	w.event(host, spec{name: "Secret Draft", start: fri, price: 0, draft: true})

	// Signed out, soonest first; the weekly series appears once; the draft never.
	all := w.discover("", url.Values{})
	if got := names(all.Data["items"].([]any)); got != "Rooftop Fridays, Free Jazz, Comedy Night" {
		t.Fatalf("soonest: %s", got)
	}
	if all.Queries != 1 {
		t.Fatalf("Discover took %d queries", all.Queries)
	}
	if got := names(w.discover("", url.Values{"sort": {"cheapest"}}).Data["items"].([]any)); got != "Free Jazz, Comedy Night, Rooftop Fridays" {
		t.Fatalf("cheapest: %s", got)
	}

	// One day shows that day's date of the series.
	second := fri.AddDate(0, 0, 7)
	onDay := w.discover("", url.Values{"on": {second.Format(time.DateOnly)}}).Data["items"].([]any)
	if len(onDay) != 1 {
		t.Fatalf("on the second Friday: %s", names(onDay))
	}
	starts, _ := time.Parse(time.RFC3339, onDay[0].(map[string]any)["startsAt"].(string))
	if !starts.Equal(second) {
		t.Fatalf("the card should carry the second Friday's date, got %v", starts)
	}

	for label, query := range map[string]url.Values{
		"free":     {"free": {"true"}},
		"priceMax": {"priceMax": {"300000"}},
		"category": {"category": {"comedy"}},
	} {
		got := names(w.discover("", query).Data["items"].([]any))
		want := map[string]string{"free": "Free Jazz", "priceMax": "Free Jazz, Comedy Night", "category": "Comedy Night"}[label]
		if got != want {
			t.Errorf("%s: got %q, want %q", label, got, want)
		}
	}

	// Pages follow each other without gaps or repeats, in either order.
	for _, sort := range []string{"soonest", "cheapest"} {
		var seen []string
		cursor := ""
		for range 5 {
			query := url.Values{"limit": {"1"}, "sort": {sort}}
			if cursor != "" {
				query.Set("cursor", cursor)
			}
			page := w.discover("", query)
			seen = append(seen, names(page.Data["items"].([]any)))
			next, _ := page.Data["nextCursor"].(string)
			if next == "" {
				break
			}
			cursor = next
		}
		if len(seen) != 3 {
			t.Fatalf("%s pages: %v", sort, seen)
		}
	}

	// The location filter's cities: this one, with its three live events (not the draft).
	found := false
	for _, item := range w.a.Call("GET", "/discover/cities", "", nil).Expect(t, 200, "").Data["items"].([]any) {
		city := item.(map[string]any)
		if strings.EqualFold(city["city"].(string), w.city) {
			found = true
			if city["events"] != float64(3) {
				t.Fatalf("%s has %v events listed; want 3", w.city, city["events"])
			}
		}
	}
	if !found {
		t.Fatalf("%s isn't among the cities", w.city)
	}

	w.a.Call("GET", "/discover?when=someday", "", nil).Expect(t, 400, "VALIDATION_FAILED")
	w.a.Call("GET", "/discover?lat=6.5", "", nil).Expect(t, 400, "VALIDATION_FAILED")
	w.a.Call("GET", "/discover?category=Not%20A%20Slug", "", nil).Expect(t, 400, "VALIDATION_FAILED")
	w.a.Call("GET", "/discover?cursor=garbage", "", nil).Expect(t, 400, "CURSOR_INVALID")
}

func TestHappeningNowAndTheMap(t *testing.T) {
	w := newWorld(t)
	host := w.a.SignUp("Host")
	now := time.Now()
	liveID, liveDate := w.event(host, spec{name: "On Right Now", start: now.Add(-time.Hour), hours: 3, price: 100000})
	w.event(host, spec{name: "Later Tonight", start: now.Add(2 * time.Hour), price: 100000, dLat: 0.003})
	w.event(host, spec{name: "Far Away", start: now.Add(2 * time.Hour), price: 100000, dLat: 1})

	live := w.discover("", url.Values{"when": {"now"}}).Data["items"].([]any)
	if names(live) != "On Right Now" {
		t.Fatalf("happening now: %s", names(live))
	}

	// Sell out the live one, then look at the map around the city.
	var tierID string
	w.a.Pool.QueryRow(context.Background(), "SELECT id FROM ticket_tiers WHERE event_id = $1", liveID).Scan(&tierID)
	w.a.Pool.Exec(context.Background(), "INSERT INTO tier_sales (occurrence_id, tier_id, sold) VALUES ($1, $2, 10)", liveDate, tierID)

	query := url.Values{"lat": {fmt.Sprint(w.lat)}, "lng": {fmt.Sprint(w.lng)}, "radiusKm": {"2"}}
	pins := w.a.Call("GET", "/discover/map?"+query.Encode(), "", nil).Expect(t, 200, "")
	got := pins.Data["pins"].([]any)
	if len(got) != 2 || pins.Queries != 1 {
		t.Fatalf("pins within 2 km: %v (%d queries)", got, pins.Queries)
	}
	first := got[0].(map[string]any)
	if first["name"] != "On Right Now" || first["liveNow"] != true || first["soldOut"] != true {
		t.Fatalf("live pin: %v", first)
	}
	w.a.Call("GET", "/discover/map", "", nil).Expect(t, 400, "VALIDATION_FAILED")
}

func TestCalendarMonth(t *testing.T) {
	w := newWorld(t)
	host := w.a.SignUp("Host")
	fri := friday()
	w.event(host, spec{name: "Weekly", start: fri, price: 0, weekly: true})
	w.event(host, spec{name: "Same Night", start: fri.Add(time.Hour), price: 0})

	month := fri.Format("2006-01")
	got := w.a.Call("GET", "/discover/calendar?"+url.Values{"month": {month}, "city": {w.city}}.Encode(), "", nil).Expect(t, 200, "")
	days := map[string]float64{}
	for _, d := range got.Data["days"].([]any) {
		day := d.(map[string]any)
		days[day["date"].(string)] = day["events"].(float64)
	}
	if days[fri.Format(time.DateOnly)] != 2 {
		t.Fatalf("the first Friday should have 2 events: %v", days)
	}
	if next := fri.AddDate(0, 0, 7); next.Format("2006-01") == month && days[next.Format(time.DateOnly)] != 1 {
		t.Fatalf("the next Friday should have the series: %v", days)
	}
	w.a.Call("GET", "/discover/calendar?month=2027-13", "", nil).Expect(t, 400, "VALIDATION_FAILED")
}

func TestHome(t *testing.T) {
	w := newWorld(t)
	host := w.a.SignUp("Host")
	fan := w.a.SignUp("Fan")
	fri := friday()
	// Home looks two months ahead; keep everything inside that.
	soon := time.Now().Add(48 * time.Hour)
	w.event(host, spec{name: "Afro Night", start: soon, price: 500000, categories: []string{"music", "nightlife"}})
	w.event(host, spec{name: "Tech Meetup", start: soon.Add(time.Hour), price: 0, categories: []string{"tech"}})
	other := w.a.SignUp("Other Host")
	w.event(other, spec{name: "Pottery Class", start: soon.Add(2 * time.Hour), price: 0, categories: []string{"education"}})
	w.event(host, spec{name: "Weekend Rave", start: fri.AddDate(0, 0, -7).Add(time.Hour), price: 0, categories: []string{"nightlife"}})

	// Someone new in this city: nothing to go on, so Start here.
	w.a.Call("PATCH", "/me", fan.Access, map[string]any{"city": w.city}).Expect(t, 200, "")
	fresh := w.a.Call("GET", "/home", fan.Access, nil).Expect(t, 200, "")
	if len(fresh.Data["forYou"].([]any)) != 0 || len(fresh.Data["startHere"].([]any)) == 0 {
		t.Fatalf("a new person should get Start here: %v", fresh.Data)
	}
	if fresh.Queries > 3 {
		t.Fatalf("Home took %d queries; the budget is 3", fresh.Queries)
	}

	// With scenes and a followed host, For you ranks: two scenes beat one, a
	// followed host counts, and nothing else makes the list.
	w.a.Call("PATCH", "/me/preferences", fan.Access, map[string]any{"preferredCategories": []string{"music", "nightlife"}}).Expect(t, 200, "")
	w.a.Call("POST", "/people/"+host.UserID+"/follow", fan.Access, nil).Expect(t, 200, "")
	home := w.a.Call("GET", "/home", fan.Access, nil).Expect(t, 200, "")
	forYou := home.Data["forYou"].([]any)
	if got := names(forYou); !strings.HasPrefix(got, "Afro Night") || strings.Contains(got, "Pottery Class") {
		t.Fatalf("for you: %s", got)
	}
	top := forYou[0].(map[string]any)["match"].(map[string]any)
	if top["score"] != float64(55) || fmt.Sprint(top["reasons"]) != "[One of your scenes A host you follow]" {
		t.Fatalf("match: %v", top)
	}
	if len(home.Data["startHere"].([]any)) != 0 {
		t.Fatal("Start here is only for people Vera knows little about")
	}
	if scenes := home.Data["scenes"].([]any); len(scenes) != 2 {
		t.Fatalf("scenes should be the person's picks: %v", scenes)
	}
	if weekend := home.Data["weekend"].([]any); len(weekend) == 0 {
		t.Fatal("the weekend should be there")
	}
	w.a.Call("GET", "/home", "", nil).Expect(t, 401, "UNAUTHORIZED")
}

func TestSearchAndBlocks(t *testing.T) {
	w := newWorld(t)
	host := w.a.SignUp("Host")
	fan := w.a.SignUp("Fan")
	word := fmt.Sprintf("Zq%dx", rand.IntN(1_000_000))
	w.event(host, spec{name: word + " Festival", start: friday(), price: 0})

	signedOut := w.a.Call("GET", "/search?q="+word, "", nil).Expect(t, 200, "")
	if len(signedOut.Data["events"].([]any)) != 1 || len(signedOut.Data["venues"].([]any)) != 1 {
		t.Fatalf("search: %v", signedOut.Data)
	}
	if len(signedOut.Data["people"].([]any)) != 0 {
		t.Fatal("people are only searched for someone signed in")
	}
	if signedOut.Queries > 3 {
		t.Fatalf("search took %d queries", signedOut.Queries)
	}

	// The host blocks the fan: their events vanish from the fan's discovery.
	w.a.Call("POST", "/people/"+fan.UserID+"/block", host.Access, nil).Expect(t, 200, "")
	if got := w.a.Call("GET", "/search?q="+word, fan.Access, nil).Expect(t, 200, "").Data["events"].([]any); len(got) != 0 {
		t.Fatal("a blocker's events showed up in search")
	}
	if got := w.discover(fan.Access, url.Values{}).Data["items"].([]any); len(got) != 0 {
		t.Fatal("a blocker's events showed up in Discover")
	}
}

// The next 7 days come before the next 30, and those before anything later,
// however well the later ones suit someone.
func TestNearerEventsComeFirst(t *testing.T) {
	w := newWorld(t)
	host, followed, fan := w.a.SignUp("Host"), w.a.SignUp("Followed Host"), w.a.SignUp("Fan")
	in := func(days int) time.Time { return time.Now().Add(time.Duration(days)*24*time.Hour + time.Hour) }
	w.event(followed, spec{name: "Nearest Later", start: in(40), price: 0, categories: []string{"music", "nightlife"}})
	w.event(followed, spec{name: "Nearest Month", start: in(12), price: 0, categories: []string{"music", "nightlife"}})
	w.event(host, spec{name: "Nearest Week", start: in(5), price: 0, categories: []string{"music"}})
	w.a.Call("PATCH", "/me", fan.Access, map[string]any{"city": w.city}).Expect(t, 200, "")
	const want = "Nearest Week, Nearest Month, Nearest Later"

	home := w.a.Call("GET", "/home", fan.Access, nil).Expect(t, 200, "")
	if got := names(home.Data["startHere"].([]any)); got != want {
		t.Fatalf("start here: %s", got)
	}
	w.a.Call("PATCH", "/me/preferences", fan.Access, map[string]any{"preferredCategories": []string{"music", "nightlife"}}).Expect(t, 200, "")
	w.a.Call("POST", "/people/"+followed.UserID+"/follow", fan.Access, nil).Expect(t, 200, "")
	home = w.a.Call("GET", "/home", fan.Access, nil).Expect(t, 200, "")
	if got := names(home.Data["forYou"].([]any)); got != want {
		t.Fatalf("for you: %s", got)
	}
}

// People pick a state; events say a city, or the same place another way.
func TestOnePlaceWhateverItsCalled(t *testing.T) {
	w := newWorld(t)
	same := func(a, b string) bool {
		var yes bool
		if err := w.a.Pool.QueryRow(context.Background(), "SELECT place_key($1) = place_key($2)", a, b).Scan(&yes); err != nil {
			t.Fatal(err)
		}
		return yes
	}
	for _, pair := range [][2]string{{"FCT (Abuja)", "Abuja"}, {"Federal Capital Territory", " abuja "}, {"Rivers", "Port Harcourt"}, {"Oyo", "Ibadan"},
		{"Imo", "Owerri"}, {"Lagos State", "Lagos"}, {"Edo", "Benin City"}, {"Akwa Ibom", "UYO"}, {"Accra", "accra"}} {
		if !same(pair[0], pair[1]) {
			t.Errorf("%q and %q should be one place", pair[0], pair[1])
		}
	}
	for _, pair := range [][2]string{{"Lagos", "Abuja"}, {"Ogun", "Osun"}, {"Rivers", "Cross River"}, {"Niger", "Nigeria"}, {"", "Lagos"}} {
		if same(pair[0], pair[1]) {
			t.Errorf("%q and %q are different places", pair[0], pair[1])
		}
	}

	// Someone whose city is FCT (Abuja) sees what's saved as Abuja.
	host, fan := w.a.SignUp("Host"), w.a.SignUp("Fan")
	id, _ := w.event(host, spec{name: "Capital Night " + w.city, start: time.Now().Add(26 * time.Hour), price: 0, categories: []string{"music"}})
	if _, err := w.a.Pool.Exec(context.Background(), "UPDATE events SET city = 'Abuja' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	w.a.Call("PATCH", "/me", fan.Access, map[string]any{"city": "FCT (Abuja)"}).Expect(t, 200, "")
	w.a.Call("PATCH", "/me/preferences", fan.Access, map[string]any{"preferredCategories": []string{"music"}}).Expect(t, 200, "")
	w.a.Call("POST", "/people/"+host.UserID+"/follow", fan.Access, nil).Expect(t, 200, "")
	home := w.a.Call("GET", "/home", fan.Access, nil).Expect(t, 200, "")
	if got := names(home.Data["forYou"].([]any)); !strings.Contains(got, "Capital Night "+w.city) {
		t.Fatalf("home in FCT (Abuja): %s", got)
	}
	found := w.a.Call("GET", "/discover?city=FCT+%28Abuja%29&limit=50", "", nil).Expect(t, 200, "")
	if got := names(found.Data["items"].([]any)); !strings.Contains(got, "Capital Night "+w.city) {
		t.Fatalf("discover in FCT (Abuja): %s", got)
	}
}
