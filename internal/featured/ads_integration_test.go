//go:build integration

package featured_test

import (
	"context"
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
	host := a.SignUp("Host")
	viewer := a.SignUp("Viewer")
	now := time.Now().In(lagos)
	todayLagos := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	eventID := publish(t, a, host, todayLagos.AddDate(0, 0, 60))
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
		t.Fatalf("a featured event two months off isn't on Home (%d queries)", home.Queries)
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
