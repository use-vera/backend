//go:build integration

package featured_test

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

var lagos, _ = time.LoadLocation("Africa/Lagos")

// publish makes a published event whose one date starts on day (Lagos) at 8pm.
func publish(t *testing.T, a *testapp.App, host testapp.SignedIn, day time.Time) string {
	t.Helper()
	start := time.Date(day.Year(), day.Month(), day.Day(), 20, 0, 0, 0, lagos)
	if start.Before(time.Now()) {
		start = time.Now().Add(time.Hour)
	}
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Featured Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(5 * time.Hour).UTC().Format(time.RFC3339), "publish": true,
		"tiers": []map[string]any{{"name": "Free", "priceKobo": 0, "quantity": 100}},
	}).Expect(t, 201, "")
	return created.Data["event"].(map[string]any)["id"].(string)
}

// farDay is a day far enough ahead (and random) that other runs' bookings
// don't share it; anything left on it from before is cleared.
func farDay(t *testing.T, a *testapp.App) time.Time {
	t.Helper()
	now := time.Now().In(lagos)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 200+rand.IntN(3000))
	ctx := context.Background()
	a.Pool.Exec(ctx, "DELETE FROM featured_slots WHERE day = $1", day)
	a.Pool.Exec(ctx, "DELETE FROM featured_days WHERE day = $1", day)
	return day
}

func book(a *testapp.App, host testapp.SignedIn, eventID string, day time.Time, days int) testapp.Response {
	return a.Call("POST", "/events/"+eventID+"/featured", host.Access, map[string]any{"firstDay": day.Format(time.DateOnly), "days": days})
}

func TestBookingFeaturedDays(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	other := a.SignUp("Other")
	day := farDay(t, a)
	eventID := publish(t, a, host, day.AddDate(0, 0, 5))

	availability := a.Call("GET", "/featured/availability?from="+day.Format(time.DateOnly)+"&days=3", host.Access, nil).Expect(t, 200, "").Data
	if availability["pricePerDayKobo"] != float64(200000) || len(availability["days"].([]any)) != 3 ||
		availability["days"].([]any)[0].(map[string]any)["placesLeft"] != float64(10) {
		t.Fatalf("availability: %v", availability)
	}

	book(a, other, eventID, day, 2).Expect(t, 403, "FORBIDDEN")
	book(a, host, eventID, day, 0).Expect(t, 400, "VALIDATION_FAILED")
	book(a, host, eventID, day.AddDate(0, 0, 3), 5).Expect(t, 400, "VALIDATION_FAILED") // runs past the event
	booking := book(a, host, eventID, day, 2).Expect(t, 201, "").Data["booking"].(map[string]any)
	if booking["amountKobo"] != float64(400000) || booking["status"] != "pending" || booking["authorizationUrl"] == nil {
		t.Fatalf("booking: %v", booking)
	}
	if left := a.Call("GET", "/featured/availability?from="+day.Format(time.DateOnly)+"&days=1", host.Access, nil).Expect(t, 200, "").
		Data["days"].([]any)[0].(map[string]any)["placesLeft"]; left != float64(9) {
		t.Fatalf("places left while paying: %v", left)
	}

	a.Paystack.Pay(booking["reference"].(string))
	paid := a.Call("POST", "/featured/"+booking["id"].(string)+"/verify", host.Access, nil).Expect(t, 200, "").Data["booking"].(map[string]any)
	if paid["status"] != "paid" {
		t.Fatalf("after paying: %v", paid)
	}
	book(a, host, eventID, day.AddDate(0, 0, 1), 1).Expect(t, 409, "ALREADY_FEATURED")
	// Vera keeps ₦4,000 less Paystack's 1.5% + ₦100 (₦160).
	var kept int64
	a.Pool.QueryRow(context.Background(), `SELECT sum(CASE WHEN to_account = 'vera' THEN amount_kobo ELSE -amount_kobo END)
		FROM ledger_entries WHERE featured_booking_id = $1`, booking["id"]).Scan(&kept)
	if kept != 400000-16000 {
		t.Fatalf("Vera kept %d kobo", kept)
	}
	// The webhook arriving afterwards changes nothing.
	body, signature := a.Paystack.Webhook(booking["reference"].(string))
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": signature}).Expect(t, 200, "")
	var entries int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM ledger_entries WHERE featured_booking_id = $1", booking["id"]).Scan(&entries)
	if entries != 2 {
		t.Fatalf("%d ledger rows", entries)
	}
	if listed := a.Call("GET", "/events/"+eventID+"/featured", host.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(listed) != 1 {
		t.Fatalf("bookings: %v", listed)
	}
}

func TestAFullDayCantBeOverbooked(t *testing.T) {
	a := testapp.New(t)
	day := farDay(t, a)
	hosts := make([]testapp.SignedIn, 14)
	events := make([]string, len(hosts))
	for i := range hosts {
		hosts[i] = a.SignUp("Host")
		events[i] = publish(t, a, hosts[i], day)
	}
	var wg sync.WaitGroup
	statuses := make([]int, len(hosts))
	for i := range hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i] = book(a, hosts[i], events[i], day, 1).Status
		}()
	}
	wg.Wait()
	booked := 0
	for _, status := range statuses {
		if status == 201 {
			booked++
		}
	}
	if booked != 10 {
		t.Fatalf("%d bookings for a day with 10 places: %v", booked, statuses)
	}
	extra := a.SignUp("Late Host")
	book(a, extra, publish(t, a, extra, day), day, 1).Expect(t, 409, "FEATURED_FULL")
}

func TestUnpaidBookingsGiveTheirDaysBack(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	day := farDay(t, a)
	eventID := publish(t, a, host, day)
	booking := book(a, host, eventID, day, 1).Expect(t, 201, "").Data["booking"].(map[string]any)
	ctx := context.Background()
	a.Pool.Exec(ctx, "UPDATE featured_bookings SET expires_at = now() - interval '1 minute' WHERE id = $1", booking["id"])
	if expired, err := a.Featured.ExpireHolds(ctx); err != nil || expired < 1 {
		t.Fatalf("expired %d (%v)", expired, err)
	}
	if left := a.Call("GET", "/featured/availability?from="+day.Format(time.DateOnly)+"&days=1", host.Access, nil).Expect(t, 200, "").
		Data["days"].([]any)[0].(map[string]any)["placesLeft"]; left != float64(10) {
		t.Fatalf("places after expiry: %v", left)
	}
	// Paid late, with the day still free: it goes through anyway.
	a.Paystack.Pay(booking["reference"].(string))
	if paid := a.Call("POST", "/featured/"+booking["id"].(string)+"/verify", host.Access, nil).Expect(t, 200, "").Data["booking"].(map[string]any); paid["status"] != "paid" {
		t.Fatalf("late payment: %v", paid)
	}

	// Paid late, with the day gone since: refunded.
	second := a.SignUp("Second Host")
	secondEvent := publish(t, a, second, day)
	late := book(a, second, secondEvent, day, 1).Expect(t, 201, "").Data["booking"].(map[string]any)
	a.Pool.Exec(ctx, "UPDATE featured_bookings SET expires_at = now() - interval '1 minute' WHERE id = $1", late["id"])
	a.Featured.ExpireHolds(ctx)
	a.Pool.Exec(ctx, "UPDATE featured_days SET taken = 10 WHERE day = $1", day)
	a.Paystack.Pay(late["reference"].(string))
	if refused := a.Call("POST", "/featured/"+late["id"].(string)+"/verify", second.Access, nil).Expect(t, 200, "").Data["booking"].(map[string]any); refused["status"] != "refund_due" {
		t.Fatalf("late payment for a full day: %v", refused)
	}
	if sent, err := a.Featured.SendRefunds(ctx); err != nil || sent < 1 || a.Paystack.RefundedFor(late["reference"].(string)) != 200000 {
		t.Fatalf("refunds sent %d (%v)", sent, err)
	}
}

// atNoon keeps a test that starts a run today from depending on the hour:
// from 6pm, today's runs start tomorrow.
func atNoon(a *testapp.App) {
	now := time.Now().In(lagos)
	a.Featured.SetClock(func() time.Time { return time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, lagos) })
}

func TestFeaturedEventsShowOnHome(t *testing.T) {
	a := testapp.New(t)
	atNoon(a)
	host := a.SignUp("Host")
	viewer := a.SignUp("Viewer")
	now := time.Now().In(lagos)
	todayLagos := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	eventID := publish(t, a, host, todayLagos.AddDate(0, 0, 2))
	// Today has 10 places and every run of this test takes one, so earlier
	// runs' places (test accounts only) are freed first, and this run's when
	// it ends.
	freeTestPlaces(t, a, todayLagos, "")
	t.Cleanup(func() { freeTestPlaces(t, a, todayLagos, eventID) })
	booking := book(a, host, eventID, todayLagos, 1).Expect(t, 201, "").Data["booking"].(map[string]any)
	a.Paystack.Pay(booking["reference"].(string))
	a.Call("POST", "/featured/"+booking["id"].(string)+"/verify", host.Access, nil).Expect(t, 200, "")

	home := a.Call("GET", "/home", viewer.Access, nil).Expect(t, 200, "")
	if home.Queries > 3 {
		t.Fatalf("Home took %d queries", home.Queries)
	}
	found := false
	for _, card := range home.Data["featured"].([]any) {
		if card.(map[string]any)["eventId"] == eventID || card.(map[string]any)["id"] == eventID {
			found = true
		}
	}
	if !found {
		t.Fatalf("the featured event isn't on Home: %v", home.Data["featured"])
	}
}

// freeTestPlaces gives back featured places on a day held by events of test
// accounts (or by one event), as if those bookings had been cancelled.
func freeTestPlaces(t *testing.T, a *testapp.App, day time.Time, eventID string) {
	t.Helper()
	_, err := a.Pool.Exec(context.Background(), `
		WITH gone AS (
			DELETE FROM featured_slots s USING events e, users u
			WHERE s.day = $1 AND e.id = s.event_id AND u.id = e.organizer_id
			  AND u.email LIKE 'test-%@example.com' AND ($2 = '' OR s.event_id::text = $2)
			RETURNING s.day
		)
		UPDATE featured_days f SET taken = greatest(f.taken - (SELECT count(*) FROM gone), 0)
		WHERE f.day = $1 AND EXISTS (SELECT 1 FROM gone)`, day.Format(time.DateOnly), eventID)
	if err != nil {
		t.Fatalf("freeing featured places: %v", err)
	}
}
