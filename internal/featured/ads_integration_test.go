//go:build integration

package featured_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

// sellBanners puts banners on sale for one test; they aren't yet by default.
func sellBanners(t *testing.T, a *testapp.App) {
	t.Helper()
	set := func(on bool) {
		if _, err := a.Pool.Exec(context.Background(), "UPDATE ad_formats SET on_sale = $1 WHERE format = 'banner'", on); err != nil {
			t.Fatal(err)
		}
	}
	set(true)
	t.Cleanup(func() { set(false) })
}

func bannerPicture(t *testing.T, a *testapp.App, who testapp.SignedIn, width, height int) string {
	t.Helper()
	permission := a.Call("POST", "/uploads", who.Access, map[string]any{"purpose": "ad_banner", "kind": "image"}).Expect(t, 201, "").Data
	a.Cloudinary.UploadSized(permission, "image", "jpg", 1000, width, height)
	return permission["uploadId"].(string)
}

func promote(a *testapp.App, host testapp.SignedIn, eventID string, day time.Time, days int, extra map[string]any) testapp.Response {
	body := map[string]any{"formats": []string{"featured"}, "firstDay": day.Format(time.DateOnly), "days": days}
	for k, v := range extra {
		body[k] = v
	}
	return a.Call("POST", "/events/"+eventID+"/ads", host.Access, body)
}

// left is a format's places on a day, and how many the asker can still take.
func left(t *testing.T, a *testapp.App, who testapp.SignedIn, format string, day time.Time) (places, yours float64) {
	t.Helper()
	options := a.Call("GET", "/ads/options?from="+day.Format(time.DateOnly)+"&days=1", who.Access, nil).Expect(t, 200, "").Data
	for _, f := range options["formats"].([]any) {
		if f := f.(map[string]any); f["format"] == format {
			d := f["days"].([]any)[0].(map[string]any)
			return d["placesLeft"].(float64), d["yoursLeft"].(float64)
		}
	}
	t.Fatalf("no %s in %v", format, options)
	return 0, 0
}

func pay(t *testing.T, a *testapp.App, host testapp.SignedIn, booking map[string]any) map[string]any {
	t.Helper()
	a.Paystack.Pay(booking["reference"].(string))
	return a.Call("POST", "/featured/"+booking["id"].(string)+"/verify", host.Access, nil).Expect(t, 200, "").Data["booking"].(map[string]any)
}

func bookingOf(r testapp.Response) map[string]any { return r.Data["booking"].(map[string]any) }

func TestBuyingABannerAndFeaturedTogether(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	day := farDay(t, a)
	eventID := publish(t, a, host, day.AddDate(0, 0, 9))

	// Not on sale until the team says so.
	promote(a, host, eventID, day, 3, map[string]any{"formats": []string{"banner"}, "bannerUploadId": bannerPicture(t, a, host, 1600, 800)}).Expect(t, 409, "AD_NOT_ON_SALE")
	sellBanners(t, a)

	both := map[string]any{"formats": []string{"banner", "featured"}}
	promote(a, host, eventID, day, 3, both).Expect(t, 400, "VALIDATION_FAILED") // no picture
	both["bannerUploadId"] = bannerPicture(t, a, host, 1080, 1350)
	promote(a, host, eventID, day, 3, both).Expect(t, 400, "BANNER_SHAPE")
	stranger := a.SignUp("Stranger")
	both["bannerUploadId"] = bannerPicture(t, a, stranger, 1600, 800)
	promote(a, host, eventID, day, 3, both).Expect(t, 400, "UPLOAD_NOT_FOUND")
	both["bannerUploadId"] = bannerPicture(t, a, host, 1600, 800)
	promote(a, host, eventID, day, 4, both).Expect(t, 400, "VALIDATION_FAILED") // not a length on offer
	promote(a, host, eventID, day, 3, map[string]any{"formats": []string{"billboard"}}).Expect(t, 400, "VALIDATION_FAILED")
	now := time.Now().In(lagos)
	both["firstDay"] = now.Format(time.DateOnly)
	promote(a, host, eventID, day, 3, both).Expect(t, 400, "VALIDATION_FAILED") // a banner needs a day to be checked
	delete(both, "firstDay")

	booking := bookingOf(promote(a, host, eventID, day, 3, both).Expect(t, 201, ""))
	// ₦2,000 a day featured and ₦5,000 a day for the banner.
	if booking["amountKobo"] != float64(3*(200000+500000)) || booking["review"] != "waiting" || booking["bannerUrl"] == nil {
		t.Fatalf("booking: %v", booking)
	}
	for format, places := range map[string]float64{"featured": 10, "banner": 5} {
		if free, yours := left(t, a, host, format, day); free != places-1 || yours != 1 {
			t.Fatalf("%s: %v places left, %v of them mine", format, free, yours)
		}
	}
	if paid := pay(t, a, host, booking); paid["status"] != "paid" {
		t.Fatalf("after paying: %v", paid)
	}

	mine := a.Call("GET", "/me/ads", host.Access, nil).Expect(t, 200, "")
	ad := mine.Data["items"].([]any)[0].(map[string]any)
	if ad["state"] != "scheduled" || ad["eventName"] != "Featured Night" || ad["lastDay"] != day.AddDate(0, 0, 2).Format(time.DateOnly) {
		t.Fatalf("my ads: %v", ad)
	}
	if theirs := a.Call("GET", "/me/ads", stranger.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(theirs) != 0 {
		t.Fatalf("someone else's ads: %v", theirs)
	}

	// A banner alone waits on the team.
	alone := map[string]any{"formats": []string{"banner"}, "bannerUploadId": bannerPicture(t, a, host, 1600, 800)}
	pay(t, a, host, bookingOf(promote(a, host, eventID, day.AddDate(0, 0, 4), 1, alone).Expect(t, 201, "")))
	if state := a.Call("GET", "/me/ads", host.Access, nil).Expect(t, 200, "").Data["items"].([]any)[0].(map[string]any)["state"]; state != "in_review" {
		t.Fatalf("a banner nobody has looked at: %v", state)
	}
}

func TestAnOrganizerCantTakeMoreThanTwoPlacesADay(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	day := farDay(t, a)
	events := make([]string, 4)
	for i := range events {
		events[i] = publish(t, a, host, day.AddDate(0, 0, 4))
	}
	// All at once, so none can slip past while another is being counted.
	statuses := make([]int, len(events))
	var wg sync.WaitGroup
	for i := range events {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i] = promote(a, host, events[i], day, 1, nil).Status
		}()
	}
	wg.Wait()
	booked, refused := 0, ""
	for i, status := range statuses {
		if status == 201 {
			booked++
		} else {
			refused = events[i]
		}
	}
	if booked != 2 {
		t.Fatalf("%d places for one organizer: %v", booked, statuses)
	}
	promote(a, host, refused, day, 1, nil).Expect(t, 409, "AD_LIMIT")
	// A run that touches the full day is refused whole; other days are fine.
	promote(a, host, refused, day.AddDate(0, 0, 1), 3, nil).Expect(t, 201, "")
	if free, yours := left(t, a, host, "featured", day); free != 8 || yours != 0 {
		t.Fatalf("after the limit: %v free, %v mine", free, yours)
	}
}

func TestTryingAgainAfterClosingThePaymentPage(t *testing.T) {
	a := testapp.New(t)
	sellBanners(t, a)
	host := a.SignUp("Host")
	day := farDay(t, a)
	eventID := publish(t, a, host, day.AddDate(0, 0, 4))
	banner := map[string]any{"formats": []string{"banner"}, "bannerUploadId": bannerPicture(t, a, host, 1600, 800)}

	first := bookingOf(promote(a, host, eventID, day, 3, banner).Expect(t, 201, ""))
	// Same choice again, same picture: the first try's places are theirs to reuse.
	second := bookingOf(promote(a, host, eventID, day, 3, banner).Expect(t, 201, ""))
	if free, _ := left(t, a, host, "banner", day); free != 4 || second["id"] == first["id"] || second["bannerUrl"] != first["bannerUrl"] {
		t.Fatalf("%v places left after a second try", free)
	}
	pay(t, a, host, second)
	// Paying the first one's page after all: its days are gone, so it goes back.
	if late := pay(t, a, host, first); late["status"] != "refund_due" {
		t.Fatalf("paying twice: %v", late)
	}

	// Paid for, but the page was closed before Vera heard: kept, not replaced.
	other := publish(t, a, host, day.AddDate(0, 0, 4))
	unheard := bookingOf(promote(a, host, other, day, 1, nil).Expect(t, 201, ""))
	a.Paystack.Pay(unheard["reference"].(string))
	promote(a, host, other, day, 1, nil).Expect(t, 409, "ALREADY_FEATURED")
	if ad := a.Call("GET", "/me/ads", host.Access, nil).Expect(t, 200, "").Data["items"].([]any)[0].(map[string]any); ad["id"] != unheard["id"] || ad["status"] != "paid" {
		t.Fatalf("the paid booking: %v", ad)
	}
}

func TestAFeaturedEventShowsHoweverFarOffItIs(t *testing.T) {
	a := testapp.New(t)
	atNoon(a)
	host := a.SignUp("Host")
	viewer := a.SignUp("Viewer")
	now := time.Now().In(lagos)
	todayLagos := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	eventID := publish(t, a, host, todayLagos.AddDate(0, 0, 90))
	freeTestPlaces(t, a, todayLagos, "")
	t.Cleanup(func() { freeTestPlaces(t, a, todayLagos, eventID) })
	a.Call("POST", "/people/"+host.UserID+"/follow", viewer.Access, nil).Expect(t, 200, "")
	shownIn := func(items any) bool {
		for _, item := range items.([]any) {
			if item.(map[string]any)["id"] == eventID {
				return true
			}
		}
		return false
	}
	pending := bookingOf(promote(a, host, eventID, todayLagos, 1, nil).Expect(t, 201, ""))
	if shownIn(a.Call("GET", "/featured", "", nil).Expect(t, 200, "").Data["items"]) {
		t.Fatal("shown before it was paid for")
	}
	pay(t, a, host, pending)

	home := a.Call("GET", "/home", viewer.Access, nil).Expect(t, 200, "")
	if !shownIn(home.Data["featured"]) || home.Queries > 3 {
		t.Fatalf("a featured event three months off isn't on Home (%d queries)", home.Queries)
	}
	// Paid places are only the featured ones: it isn't also passed off as a pick.
	if shownIn(home.Data["forYou"]) || shownIn(home.Data["startHere"]) {
		t.Fatal("a far-off featured event was mixed into the picks")
	}
	// Signed out, too, and by city.
	if !shownIn(a.Call("GET", "/featured?city=lagos", "", nil).Expect(t, 200, "").Data["items"]) {
		t.Fatal("not shown to someone signed out in Lagos")
	}
	if shownIn(a.Call("GET", "/featured?city=Abuja", "", nil).Expect(t, 200, "").Data["items"]) {
		t.Fatal("shown in another city")
	}
}

func approve(t *testing.T, a *testapp.App, bookingID any) {
	t.Helper()
	if _, err := a.Pool.Exec(context.Background(), "UPDATE featured_bookings SET review = 'approved' WHERE id = $1", bookingID); err != nil {
		t.Fatal(err)
	}
}

// startsToday moves a paid banner's one day to today: a banner can only be
// bought from tomorrow.
func startsToday(t *testing.T, a *testapp.App, bookingID any) {
	t.Helper()
	ctx := context.Background()
	if _, err := a.Pool.Exec(ctx, "UPDATE featured_slots SET day = (now() AT TIME ZONE 'Africa/Lagos')::date WHERE booking_id = $1", bookingID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Pool.Exec(ctx, "DELETE FROM featured_slots WHERE booking_id = $1", bookingID) })
}

func TestBannersTakeTurnsAndAreCounted(t *testing.T) {
	a := testapp.New(t)
	sellBanners(t, a)
	ctx := context.Background()
	viewer := a.SignUp("Viewer")
	day := farDay(t, a)
	var hosts []testapp.SignedIn
	var ads []string
	for range 3 {
		host := a.SignUp("Host")
		eventID := publish(t, a, host, day)
		booking := bookingOf(promote(a, host, eventID, day, 1, map[string]any{"formats": []string{"banner"}, "bannerUploadId": bannerPicture(t, a, host, 1600, 800)}).Expect(t, 201, ""))
		pay(t, a, host, booking)
		startsToday(t, a, booking["id"])
		hosts, ads = append(hosts, host), append(ads, booking["id"].(string))
	}
	order := func(token string) (mine []string) {
		out := a.Call("GET", "/ads/banners", token, nil).Expect(t, 200, "")
		if out.Queries > 1 || out.Data["rotateSeconds"] != float64(10) {
			t.Fatalf("banners: %d queries, %v", out.Queries, out.Data)
		}
		for _, item := range out.Data["items"].([]any) {
			for _, ad := range ads {
				if item.(map[string]any)["adId"] == ad {
					mine = append(mine, ad)
				}
			}
		}
		return mine
	}
	if shown := order(""); len(shown) != 0 {
		t.Fatalf("shown before the team approved them: %v", shown)
	}
	for _, ad := range ads {
		approve(t, a, ad)
	}
	see := func(token string, items ...map[string]any) testapp.Response {
		return a.Call("POST", "/ads/seen", token, map[string]any{"seen": items})
	}
	see("", map[string]any{"adId": ads[0], "format": "banner", "views": 5}, map[string]any{"adId": ads[1], "format": "banner", "views": 2, "clicks": 1}).Expect(t, 200, "")
	see(viewer.Access, map[string]any{"adId": ads[0], "format": "banner", "views": 1}).Expect(t, 200, "")
	// The least seen goes first.
	if shown := order(viewer.Access); len(shown) != 3 || shown[0] != ads[2] || shown[1] != ads[1] || shown[2] != ads[0] {
		t.Fatalf("turns: %v of %v", shown, ads)
	}

	// None of these count: an organizer looking at their own, an ad that
	// wasn't sold in that format, and more than anyone could have seen.
	see(hosts[2].Access, map[string]any{"adId": ads[2], "format": "banner", "views": 5}).Expect(t, 200, "")
	see("", map[string]any{"adId": ads[2], "format": "featured", "views": 5}).Expect(t, 200, "")
	see("", map[string]any{"adId": ads[2], "format": "banner", "views": 5000}).Expect(t, 400, "VALIDATION_FAILED")
	see("", map[string]any{"adId": "nope", "format": "banner", "views": 1}).Expect(t, 400, "VALIDATION_FAILED")
	counted := func(ad string) (views, clicks int) {
		a.Pool.QueryRow(ctx, "SELECT COALESCE(sum(views), 0), COALESCE(sum(clicks), 0) FROM ad_stats WHERE booking_id = $1", ad).Scan(&views, &clicks)
		return views, clicks
	}
	for i, want := range [][2]int{{6, 0}, {2, 1}, {0, 0}} {
		if views, clicks := counted(ads[i]); views != want[0] || clicks != want[1] {
			t.Fatalf("ad %d: %d views and %d taps, want %v", i, views, clicks, want)
		}
	}

	// Someone who blocked the organizer doesn't see their banner.
	a.Call("POST", "/people/"+hosts[2].UserID+"/block", viewer.Access, nil).Expect(t, 200, "")
	if shown := order(viewer.Access); len(shown) != 2 {
		t.Fatalf("after blocking one host: %v", shown)
	}
}

func TestBuyingLateInTheDayStartsTomorrow(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	day := farDay(t, a)
	at := func(hour int) {
		a.Featured.SetClock(func() time.Time { return time.Date(day.Year(), day.Month(), day.Day(), hour, 0, 0, 0, lagos) })
	}
	longer := publish(t, a, host, day.AddDate(0, 0, 10))
	at(17)
	if first := bookingOf(promote(a, host, longer, day, 1, nil).Expect(t, 201, ""))["firstDay"]; first != day.Format(time.DateOnly) {
		t.Fatalf("bought at 5pm, starts %v", first)
	}
	at(18)
	tomorrow := day.AddDate(0, 0, 1).Format(time.DateOnly)
	if first := bookingOf(promote(a, host, longer, day, 3, nil).Expect(t, 201, ""))["firstDay"]; first != tomorrow {
		t.Fatalf("bought at 6pm, starts %v", first)
	}
	// Apps from before get the same.
	other := publish(t, a, host, day.AddDate(0, 0, 10))
	if first := book(a, host, other, day, 2).Expect(t, 201, "").Data["booking"].(map[string]any)["firstDay"]; first != tomorrow {
		t.Fatalf("the old way, bought at 6pm, starts %v", first)
	}
	// An event that's over tonight can only be promoted tonight.
	solo := a.SignUp("Tonight Host")
	last := a.Call("POST", "/events", solo.Access, map[string]any{
		"name": "Tonight Only", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39, "publish": true,
		"startsAt": time.Date(day.Year(), day.Month(), day.Day(), 19, 0, 0, 0, lagos).UTC().Format(time.RFC3339),
		"endsAt":   time.Date(day.Year(), day.Month(), day.Day(), 23, 0, 0, 0, lagos).UTC().Format(time.RFC3339),
		"tiers":    []map[string]any{{"name": "Free", "priceKobo": 0, "quantity": 10}},
	}).Expect(t, 201, "").Data["event"].(map[string]any)["id"].(string)
	if first := bookingOf(promote(a, solo, last, day, 1, nil).Expect(t, 201, ""))["firstDay"]; first != day.Format(time.DateOnly) {
		t.Fatalf("an event tonight, bought at 6pm, starts %v", first)
	}
}

// A phone sends the whole picture and where the frame sits on it.
func TestBannerCroppedOnTheServer(t *testing.T) {
	a := testapp.New(t)
	sellBanners(t, a)
	host := a.SignUp("Host")
	day := farDay(t, a)
	eventID := publish(t, a, host, day.AddDate(0, 0, 9))
	buy := func(width, height int, position any) testapp.Response {
		return promote(a, host, eventID, day, 3, map[string]any{"formats": []string{"banner"}, "bannerUploadId": bannerPicture(t, a, host, width, height), "bannerPosition": position})
	}
	buy(1080, 1350, 1.5).Expect(t, 400, "VALIDATION_FAILED")
	buy(900, 1350, 0.5).Expect(t, 400, "BANNER_SHAPE") // too small, wherever it's cut
	for _, c := range []struct {
		width, height int
		position      float64
		crop          string
	}{{1080, 1350, 0.5, "/image/upload/c_crop,h_540,w_1080,x_0,y_405/c_limit,w_1600,f_auto,q_auto/"}, {2400, 1000, 1, "/image/upload/c_crop,h_1000,w_2000,x_400,y_0/c_limit,w_1600,f_auto,q_auto/"}} {
		url := bookingOf(buy(c.width, c.height, c.position).Expect(t, 201, ""))["bannerUrl"].(string)
		if !strings.Contains(url, c.crop) {
			t.Fatalf("%dx%d at %v: %s", c.width, c.height, c.position, url)
		}
	}
	if url := bookingOf(buy(1600, 800, 0.5).Expect(t, 201, ""))["bannerUrl"].(string); strings.Contains(url, "c_crop") || !strings.Contains(url, "/image/upload/c_limit,w_1600,f_auto,q_auto/") {
		t.Fatalf("a banner that already fit: %s", url)
	}
}

// The calendar shows the days an event already has, so nobody tries them again.
func TestOptionsShowTheDaysAnEventHas(t *testing.T) {
	a := testapp.New(t)
	sellBanners(t, a)
	host := a.SignUp("Host")
	day := farDay(t, a)
	banner := paidBanner(t, a, host, day)
	eventID, other := banner["eventId"].(string), publish(t, a, host, day.AddDate(0, 0, 5))
	booked := func(who testapp.SignedIn, event string) (out string) {
		options := a.Call("GET", "/ads/options?from="+day.Format(time.DateOnly)+"&days=5&eventId="+event, who.Access, nil).Expect(t, 200, "").Data
		for _, f := range options["formats"].([]any) {
			f := f.(map[string]any)
			for i, d := range f["days"].([]any) {
				if d.(map[string]any)["booked"] == true {
					out += fmt.Sprintf("%v%d ", f["format"], i)
				}
			}
		}
		return strings.TrimSpace(out)
	}
	if got := booked(host, eventID); got != "banner0 banner1 banner2" {
		t.Fatalf("the event's days: %q", got)
	}
	if got := booked(host, other) + booked(a.SignUp("Nosy"), eventID); got != "" {
		t.Fatalf("shown for another event, or to someone else: %q", got)
	}
	// Being paid for isn't booked: closing the payment page and trying again works.
	promote(a, host, other, day, 1, nil).Expect(t, 201, "")
	if got := booked(host, other); got != "" {
		t.Fatalf("unpaid: %q", got)
	}
	a.Call("GET", "/ads/options?eventId=mine", host.Access, nil).Expect(t, 404, "NOT_FOUND")
}
