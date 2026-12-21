//go:build integration

package featured_test

import (
	"context"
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
