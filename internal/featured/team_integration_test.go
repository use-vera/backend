//go:build integration

package featured_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

func onTeam(t *testing.T, a *testapp.App, who testapp.SignedIn, on bool) {
	t.Helper()
	if _, err := a.Pool.Exec(context.Background(), "UPDATE users SET is_admin = $2 WHERE id = $1", who.UserID, on); err != nil {
		t.Fatal(err)
	}
}

// paidBanner is a banner bought and paid for, waiting on the team.
func paidBanner(t *testing.T, a *testapp.App, host testapp.SignedIn, day time.Time, formats ...string) map[string]any {
	t.Helper()
	eventID := publish(t, a, host, day.AddDate(0, 0, 5))
	return pay(t, a, host, bookingOf(promote(a, host, eventID, day, 3,
		map[string]any{"formats": append(formats, "banner"), "bannerUploadId": bannerPicture(t, a, host, 1600, 800)}).Expect(t, 201, "")))
}

func review(a *testapp.App, who testapp.SignedIn, id any, decision, note string) testapp.Response {
	return a.Call("POST", "/admin/ads/"+id.(string)+"/review", who.Access, map[string]any{"decision": decision, "note": note})
}

func TestOnlyTheTeamGetsIntoTheAdmin(t *testing.T) {
	a := testapp.New(t)
	sellBanners(t, a)
	host := a.SignUp("Host")
	boss := a.SignUp("Boss")
	banner := paidBanner(t, a, host, farDay(t, a))
	id := banner["id"].(string)
	settings := map[string]any{"placesPerDay": 5, "onSale": true, "prices": []any{}}
	calls := []struct {
		method, path string
		body         any
	}{
		{"GET", "/admin/me", nil}, {"GET", "/admin/ads", nil}, {"GET", "/admin/ads/" + id, nil}, {"GET", "/admin/ads/settings", nil},
		{"PUT", "/admin/ads/settings/banner", settings}, {"POST", "/admin/ads/" + id + "/review", map[string]any{"decision": "approve"}},
	}
	for _, c := range calls {
		a.Call(c.method, c.path, "", c.body).Expect(t, 401, "UNAUTHORIZED")
		// Not even for their own banner.
		a.Call(c.method, c.path, host.Access, c.body).Expect(t, 403, "NOT_ADMIN")
	}
	onTeam(t, a, boss, true)
	if me := a.Call("GET", "/admin/me", boss.Access, nil).Expect(t, 200, "").Data["user"].(map[string]any); me["id"] != boss.UserID {
		t.Fatalf("who am I: %v", me)
	}
	// Taken off the team, they're out at once, with the same sign-in.
	onTeam(t, a, boss, false)
	a.Call("GET", "/admin/ads", boss.Access, nil).Expect(t, 403, "NOT_ADMIN")
}

func TestReviewingABanner(t *testing.T) {
	a := testapp.New(t)
	sellBanners(t, a)
	host, boss := a.SignUp("Ada Host"), a.SignUp("Boss")
	onTeam(t, a, boss, true)
	t.Cleanup(func() { onTeam(t, a, boss, false) })
	day := farDay(t, a)
	banner := paidBanner(t, a, host, day)
	id := banner["id"].(string)

	// The team hears by email, with the way to it.
	if email := a.Outbox.Last(t, boss.Email); !strings.Contains(email.Text, "https://admin.example.com/ads/"+id) || !strings.Contains(email.Subject, "Featured Night") {
		t.Fatalf("the team's email: %q %q", email.Subject, email.Text)
	}
	list := func(show string) (found map[string]any) {
		out := a.Call("GET", "/admin/ads?show="+show, boss.Access, nil).Expect(t, 200, "")
		for _, item := range out.Data["items"].([]any) {
			if item.(map[string]any)["id"] == id {
				found = item.(map[string]any)
			}
		}
		return found
	}
	if ad := list("waiting"); ad == nil || ad["organizerName"] != "Ada Host" || ad["state"] != "in_review" {
		t.Fatalf("waiting: %v", ad)
	}
	a.Call("GET", "/admin/ads?show=nonsense", boss.Access, nil).Expect(t, 400, "VALIDATION_FAILED")

	news := func() string {
		for _, item := range a.Call("GET", "/me/notifications", host.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
			if n := item.(map[string]any); n["kind"] == "ad_update" {
				return n["title"].(string) + ": " + n["body"].(string)
			}
		}
		return ""
	}
	review(a, boss, id, "refuse", "  ").Expect(t, 400, "VALIDATION_FAILED") // a reason is owed
	review(a, boss, id, "maybe", "").Expect(t, 400, "VALIDATION_FAILED")
	refused := review(a, boss, id, "refuse", "The date on it is wrong.").Expect(t, 200, "").Data["ad"].(map[string]any)
	if refused["review"] != "refused" || refused["reviewerName"] != "Boss" || !strings.Contains(news(), "The date on it is wrong.") {
		t.Fatalf("refused: %v, and told %q", refused, news())
	}

	// They fix it: it waits again, and only theirs to change.
	fixed := bannerPicture(t, a, host, 2000, 1000)
	stranger := a.SignUp("Stranger")
	a.Call("PUT", "/ads/"+id+"/banner", stranger.Access, map[string]any{"bannerUploadId": bannerPicture(t, a, stranger, 1600, 800)}).Expect(t, 409, "BANNER_FIXED")
	again := bookingOf(a.Call("PUT", "/ads/"+id+"/banner", host.Access, map[string]any{"bannerUploadId": fixed}).Expect(t, 200, ""))
	if again["review"] != "waiting" || again["bannerUrl"] == banner["bannerUrl"] {
		t.Fatalf("a new picture: %v", again)
	}
	if approved := review(a, boss, id, "approve", "").Expect(t, 200, "").Data["ad"].(map[string]any); approved["review"] != "approved" || approved["state"] != "scheduled" {
		t.Fatalf("approved: %v", approved)
	}
	if !strings.HasPrefix(news(), "Your banner is approved") || list("scheduled") == nil || list("waiting") != nil {
		t.Fatalf("after approving: %q", news())
	}
	// An approved picture can't be swapped for something nobody has seen,
	// nor can its money be taken back.
	a.Call("PUT", "/ads/"+id+"/banner", host.Access, map[string]any{"bannerUploadId": bannerPicture(t, a, host, 1600, 800)}).Expect(t, 409, "BANNER_FIXED")
	a.Call("POST", "/ads/"+id+"/refund", host.Access, nil).Expect(t, 409, "NOT_REFUNDABLE")
}

func TestARefusedBannersMoneyGoesBack(t *testing.T) {
	a := testapp.New(t)
	sellBanners(t, a)
	ctx := context.Background()
	host, boss := a.SignUp("Host"), a.SignUp("Boss")
	onTeam(t, a, boss, true)
	t.Cleanup(func() { onTeam(t, a, boss, false) })
	day := farDay(t, a)
	both := paidBanner(t, a, host, day, "featured")
	id := both["id"].(string)
	a.Call("POST", "/ads/"+id+"/refund", host.Access, nil).Expect(t, 409, "NOT_REFUNDABLE") // not while it might still run
	review(a, boss, id, "refuse", "Too blurry to read.").Expect(t, 200, "")
	a.Call("POST", "/ads/"+id+"/refund", a.SignUp("Stranger").Access, nil).Expect(t, 409, "NOT_REFUNDABLE")
	back := bookingOf(a.Call("POST", "/ads/"+id+"/refund", host.Access, nil).Expect(t, 200, ""))
	// The banner's ₦15,000 only: the featured place still runs.
	if back["refundKobo"] != float64(1500000) || back["refundState"] != "due" {
		t.Fatalf("giving back: %v", back)
	}
	a.Call("POST", "/ads/"+id+"/refund", host.Access, nil).Expect(t, 409, "NOT_REFUNDABLE") // once
	review(a, boss, id, "approve", "").Expect(t, 409, "NOT_REVIEWABLE")
	if free, _ := left(t, a, host, "banner", day); free != 5 {
		t.Fatalf("the banner's place wasn't given back: %v", free)
	}
	if free, _ := left(t, a, host, "featured", day); free != 9 {
		t.Fatalf("the featured place was given back too: %v", free)
	}
	if _, err := a.Featured.SendRefunds(ctx); err != nil || a.Paystack.RefundedFor(both["reference"].(string)) != 1500000 {
		t.Fatalf("Paystack was asked for %d (%v)", a.Paystack.RefundedFor(both["reference"].(string)), err)
	}
	var kept int64
	a.Pool.QueryRow(ctx, `SELECT sum(CASE WHEN to_account = 'vera' THEN amount_kobo ELSE -amount_kobo END) FROM ledger_entries WHERE featured_booking_id = $1`, id).Scan(&kept)
	// ₦21,000 paid, ₦15,000 back, and Paystack's 1.5% + ₦100 is Vera's cost.
	if want := int64(2100000 - 1500000 - (31500 + 10000)); kept != want {
		t.Fatalf("Vera kept %d kobo, want %d", kept, want)
	}

	// Nobody looked in time: the money goes back by itself.
	missed := paidBanner(t, a, host, day)
	a.Featured.SetClock(func() time.Time { return time.Date(day.Year(), day.Month(), day.Day()+2, 12, 0, 0, 0, lagos) })
	a.Featured.ReturnUnshown(ctx)
	state := func(id any) any {
		for _, item := range a.Call("GET", "/me/ads", host.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
			if ad := item.(map[string]any); ad["id"] == id {
				return ad["state"]
			}
		}
		return nil
	}
	if state(missed["id"]) != "in_review" {
		t.Fatal("sent back while its last day could still be approved")
	}
	a.Featured.SetClock(func() time.Time { return time.Date(day.Year(), day.Month(), day.Day()+3, 12, 0, 0, 0, lagos) })
	if n, err := a.Featured.ReturnUnshown(ctx); err != nil || n < 1 || state(missed["id"]) != "refunding" {
		t.Fatalf("a banner nobody approved: %d (%v), %v", n, err, state(missed["id"]))
	}
	a.Featured.SendRefunds(ctx)
	if a.Paystack.RefundedFor(missed["reference"].(string)) != 1500000 || state(missed["id"]) != "refunded" {
		t.Fatalf("its refund: %v", state(missed["id"]))
	}
}

func TestChangingPricesAndPlaces(t *testing.T) {
	a := testapp.New(t)
	ctx := context.Background()
	host, boss := a.SignUp("Host"), a.SignUp("Boss")
	onTeam(t, a, boss, true)
	t.Cleanup(func() {
		onTeam(t, a, boss, false)
		a.Pool.Exec(ctx, "UPDATE ad_formats SET places_per_day = 5, on_sale = false WHERE format = 'banner'")
		a.Pool.Exec(ctx, "UPDATE ad_prices SET price_kobo = 500000 * days WHERE format = 'banner'")
	})
	prices := func(perDay int) (out []map[string]any) {
		for _, days := range []int{1, 3, 7, 14, 30} {
			out = append(out, map[string]any{"days": days, "priceKobo": perDay * days})
		}
		return out
	}
	save := func(format string, places int, onSale bool, p []map[string]any) testapp.Response {
		return a.Call("PUT", "/admin/ads/settings/"+format, boss.Access, map[string]any{"placesPerDay": places, "onSale": onSale, "prices": p})
	}
	save("banner", 0, true, prices(100000)).Expect(t, 400, "VALIDATION_FAILED")
	save("banner", 5, true, prices(100000)[:4]).Expect(t, 400, "VALIDATION_FAILED") // one missing
	save("banner", 5, true, prices(-5)).Expect(t, 400, "VALIDATION_FAILED")
	save("billboard", 5, true, prices(100000)).Expect(t, 404, "NOT_FOUND")

	discounted := prices(800000)
	discounted[2]["priceKobo"] = 5000000 // a week for ₦50,000
	save("banner", 4, true, discounted).Expect(t, 200, "")
	day := farDay(t, a)
	eventID := publish(t, a, host, day.AddDate(0, 0, 8))
	booked := bookingOf(promote(a, host, eventID, day, 7, map[string]any{"formats": []string{"banner"}, "bannerUploadId": bannerPicture(t, a, host, 1600, 800)}).Expect(t, 201, ""))
	if free, _ := left(t, a, host, "banner", day); booked["amountKobo"] != float64(5000000) || free != 3 {
		t.Fatalf("under the new settings: %v, %v left", booked["amountKobo"], free)
	}
	// A price that changes later doesn't touch what's already booked.
	save("banner", 4, true, prices(900000)).Expect(t, 200, "")
	if paid := pay(t, a, host, booked); paid["status"] != "paid" || paid["amountKobo"] != float64(5000000) {
		t.Fatalf("paying the old price: %v", paid)
	}
	var changes int
	a.Pool.QueryRow(ctx, "SELECT count(*) FROM audit_log WHERE actor_id = $1 AND action = 'ad.settings_changed'", boss.UserID).Scan(&changes)
	if changes != 2 {
		t.Fatalf("%d changes on record", changes)
	}
}

// tellAll runs the job until it has nothing left: other tests' ads are in the
// same database, and it takes a batch at a time.
func tellAll(a *testapp.App) (int, error) {
	total := 0
	for range 50 {
		n, err := a.Featured.TellOrganizers(context.Background())
		total += n
		if err != nil || n == 0 {
			return total, err
		}
	}
	return total, nil
}

func TestRemindersAndRenewing(t *testing.T) {
	a := testapp.New(t)
	atNoon(a)
	sellBanners(t, a)
	host := a.SignUp("Host")
	day := farDay(t, a)
	banner := paidBanner(t, a, host, day)
	id, eventID := banner["id"].(string), banner["eventId"].(string)
	mine := func(id any) map[string]any {
		for _, item := range a.Call("GET", "/me/ads", host.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
			if ad := item.(map[string]any); ad["id"] == id {
				return ad
			}
		}
		t.Fatalf("%v isn't in my ads", id)
		return nil
	}

	// A banner that was never approved can't be renewed around the review.
	again := map[string]any{"formats": []string{"banner"}, "renewsId": id}
	promote(a, host, eventID, day.AddDate(0, 0, 3), 1, again).Expect(t, 409, "BANNER_NOT_APPROVED")
	approve(t, a, id)

	// The day before its last day, once, in the morning.
	reminded := func() (n int) {
		for _, item := range a.Call("GET", "/me/notifications", host.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
			if item.(map[string]any)["title"] == "Your promotion ends tomorrow" {
				n++
			}
		}
		return n
	}
	at := func(d, hour int) {
		a.Featured.SetClock(func() time.Time { return time.Date(day.Year(), day.Month(), day.Day()+d, hour, 0, 0, 0, lagos) })
	}
	for _, step := range []struct{ day, hour, want int }{{0, 12, 0}, {1, 7, 0}, {1, 10, 1}, {1, 11, 1}} {
		at(step.day, step.hour)
		if _, err := tellAll(a); err != nil || reminded() != step.want {
			t.Fatalf("day %d at %d: %d reminders (%v)", step.day, step.hour, reminded(), err)
		}
	}

	if ad := mine(id); ad["state"] != "live" || ad["canRenew"] != true {
		t.Fatalf("on its second day: %v, renew %v", ad["state"], ad["canRenew"])
	}
	// Renewed: same picture, already approved, straight after the first run.
	promote(a, a.SignUp("Other"), eventID, day.AddDate(0, 0, 3), 1, again).Expect(t, 409, "BANNER_NOT_APPROVED") // not theirs to renew
	a.Outbox.Forget(host.Email)
	next := pay(t, a, host, bookingOf(promote(a, host, eventID, day.AddDate(0, 0, 3), 3, again).Expect(t, 201, "")))
	if next["review"] != "approved" || next["bannerUrl"] != banner["bannerUrl"] || next["amountKobo"] != float64(1500000) {
		t.Fatalf("renewed: %v", next)
	}
	// Over for good: nothing left to renew.
	at(30, 12)
	if ad := mine(id); ad["state"] != "ended" || ad["canRenew"] != false {
		t.Fatalf("after the event: %v, renew %v", ad["state"], ad["canRenew"])
	}
}

// Every number the organizer sees, each counted for what it says it is.
func TestInsights(t *testing.T) {
	a := testapp.New(t)
	atNoon(a)
	sellBanners(t, a)
	ctx := context.Background()
	host, fan, late, second := a.SignUp("Host"), a.SignUp("Fan"), a.SignUp("Never Came"), a.SignUp("Second Fan")
	day := farDay(t, a)
	ad := paidBanner(t, a, host, day, "featured")
	id, eventID := ad["id"].(string), ad["eventId"].(string)
	approve(t, a, id)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := a.Pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Moved to run from today.
	exec("DELETE FROM featured_slots WHERE booking_id = $1 AND day <> $2", id, day)
	exec("UPDATE featured_slots SET day = (now() AT TIME ZONE 'Africa/Lagos')::date WHERE booking_id = $1", id)
	exec("UPDATE featured_bookings SET first_day = (now() AT TIME ZONE 'Africa/Lagos')::date WHERE id = $1", id)
	t.Cleanup(func() { a.Pool.Exec(ctx, "DELETE FROM featured_slots WHERE booking_id = $1", id) })

	visit := func(token, visitor, format string, arrived bool) {
		t.Helper()
		a.Call("POST", "/ads/visits", token, map[string]any{"adId": id, "format": format, "visitorId": visitor, "arrived": arrived}).Expect(t, 200, "")
	}
	device := func() (id string) {
		if err := a.Pool.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	phone, laptop, hostPhone := device(), device(), device()
	a.Call("POST", "/ads/seen", "", map[string]any{"seen": []any{map[string]any{"adId": id, "format": "banner", "views": 4, "clicks": 2}, map[string]any{"adId": id, "format": "featured", "views": 5, "clicks": 1}}}).Expect(t, 200, "")
	visit(fan.Access, phone, "banner", true)
	visit(fan.Access, phone, "banner", true) // back again the same day: still one person
	visit("", laptop, "featured", true)      // not signed in yet
	visit(host.Access, hostPhone, "banner", true)
	a.Call("POST", "/ads/visits", "", map[string]any{"adId": id, "format": "banner", "visitorId": "me", "arrived": true}).Expect(t, 400, "VALIDATION_FAILED")
	// Signs in to buy: the same person, and now the sale can be traced.
	visit(second.Access, laptop, "featured", false)

	page := a.Call("GET", "/events/"+eventID, fan.Access, nil).Expect(t, 200, "").Data
	buy := func(who testapp.SignedIn, n int) {
		a.Call("POST", "/events/"+eventID+"/checkout", who.Access, map[string]any{
			"dateId": page["date"].(map[string]any)["id"], "tierId": page["tiers"].([]any)[0].(map[string]any)["id"], "quantity": n}).Expect(t, 201, "")
	}
	buy(late, 4)
	buy(fan, 3)
	buy(second, 2)

	check := func(what string, got map[string]any, want map[string]int) {
		t.Helper()
		for field, n := range want {
			if got[field] != float64(n) {
				t.Fatalf("%s %s: %v, want %d", what, field, got[field], n)
			}
		}
	}
	read := func() (map[string]any, []any, []any) {
		data := a.Call("GET", "/me/ads/"+id, host.Access, nil).Expect(t, 200, "").Data
		insights := data["insights"].(map[string]any)
		return data["ad"].(map[string]any), insights["formats"].([]any), insights["days"].([]any)
	}
	whole, formats, days := read()
	check("the ad's", whole, map[string]int{"views": 9, "clicks": 3, "visits": 2, "purchases": 2, "ticketsSold": 5})
	check("the banner's", formats[0].(map[string]any), map[string]int{"views": 4, "clicks": 2, "visits": 1, "purchases": 1, "ticketsSold": 3, "spentKobo": 1500000})
	check("featured's", formats[1].(map[string]any), map[string]int{"views": 5, "clicks": 1, "visits": 1, "purchases": 1, "ticketsSold": 2, "spentKobo": 600000})
	if len(days) != 1 {
		t.Fatalf("on its first day: %d days", len(days))
	}
	check("today's", days[0].(map[string]any), map[string]int{"views": 9, "clicks": 3, "visits": 2, "purchases": 2})
	a.Call("GET", "/me/ads/"+id, fan.Access, nil).Expect(t, 404, "NOT_FOUND")

	// They come back through featured, then buy again: the last ad gets it, once.
	exec("UPDATE ad_visits SET visited_at = visited_at - interval '1 hour' WHERE booking_id = $1", id)
	visit(fan.Access, phone, "featured", true)
	buy(fan, 1)
	whole, formats, _ = read()
	check("the ad's", whole, map[string]int{"visits": 2, "purchases": 3})
	check("the banner's", formats[0].(map[string]any), map[string]int{"purchases": 1})
	check("featured's", formats[1].(map[string]any), map[string]int{"visits": 2, "purchases": 2})
	// A purchase long after the visit isn't the ad's doing.
	exec("UPDATE ad_visits SET visited_at = now() - interval '8 days' WHERE booking_id = $1", id)
	whole, _, _ = read()
	check("a week later", whole, map[string]int{"visits": 2, "purchases": 0})
}

// Told when it starts, when it's ending, and how it went: each once.
func TestOrganizersAreKeptPosted(t *testing.T) {
	a := testapp.New(t)
	atNoon(a)
	host := a.SignUp("Host")
	day := farDay(t, a)
	eventID := publish(t, a, host, day.AddDate(0, 0, 9))
	pay(t, a, host, bookingOf(promote(a, host, eventID, day, 1, nil).Expect(t, 201, "")))
	a.Outbox.Forget(host.Email)
	titles := func() string {
		var out []string
		for _, item := range a.Call("GET", "/me/notifications", host.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
			if n := item.(map[string]any); strings.Contains(n["title"].(string), "promotion") {
				out = append(out, n["title"].(string))
			}
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	for _, step := range []struct {
		day, hour int
		want      string
	}{
		{0, 8, ""},
		{0, 9, "Your promotion is live"},
		{0, 16, "Your promotion ends tonight, Your promotion is live"},
		{1, 8, "Your promotion ends tonight, Your promotion is live"},
		{1, 9, "How your promotion did, Your promotion ends tonight, Your promotion is live"},
		{1, 12, "How your promotion did, Your promotion ends tonight, Your promotion is live"},
	} {
		a.Featured.SetClock(func() time.Time {
			return time.Date(day.Year(), day.Month(), day.Day()+step.day, step.hour, 0, 0, 0, lagos)
		})
		if _, err := tellAll(a); err != nil {
			t.Fatal(err)
		}
		if got := titles(); got != step.want {
			t.Fatalf("day %d at %d: %q", step.day, step.hour, got)
		}
	}
	if report := a.Outbox.Last(t, host.Email); !strings.Contains(report.Subject, "How your promotion for") || !strings.Contains(report.Text, "Click-through rate: 0%") {
		t.Fatalf("the report: %q\n%s", report.Subject, report.Text)
	}
}
