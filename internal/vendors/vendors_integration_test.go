//go:build integration

package vendors_test

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
	"github.com/use-vera/backend/internal/vendors"
)

const picture = "https://res.cloudinary.com/vera-test/image/upload/vera/avatars/x/logo.jpg"

// publish makes a published event starting in ten days.
func publish(t *testing.T, a *testapp.App, host testapp.SignedIn) string {
	t.Helper()
	start := time.Now().Add(10 * 24 * time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Stall Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(5 * time.Hour).UTC().Format(time.RFC3339), "publish": true,
		"tiers": []map[string]any{{"name": "Free", "priceKobo": 0, "quantity": 100}},
	}).Expect(t, 201, "")
	return created.Data["event"].(map[string]any)["id"].(string)
}

// becomeVendor sets up a vendor profile and returns its id.
func becomeVendor(t *testing.T, a *testapp.App, who testapp.SignedIn, name string) string {
	t.Helper()
	saved := a.Call("PUT", "/me/vendor", who.Access, map[string]any{"name": name, "city": "Lagos", "categories": []string{"food"}}).Expect(t, 200, "")
	return saved.Data["vendor"].(map[string]any)["id"].(string)
}

// plan saves a stall plan with the given types (name → fee in kobo, quantity).
func plan(t *testing.T, a *testapp.App, host testapp.SignedIn, eventID string, requests bool, types ...map[string]any) map[string]any {
	t.Helper()
	return a.Call("PUT", "/events/"+eventID+"/stall-plan", host.Access, map[string]any{
		"acceptsRequests": requests, "payBy": time.Now().Add(7 * 24 * time.Hour).UTC().Format(time.RFC3339), "types": types,
	}).Expect(t, 200, "").Data
}

func stall(r testapp.Response) map[string]any { return r.Data["stall"].(map[string]any) }

func youCan(s map[string]any) []string {
	out := []string{}
	for _, a := range s["youCan"].([]any) {
		out = append(out, a.(string))
	}
	return out
}

func pending(t *testing.T, a *testapp.App, who testapp.SignedIn) float64 {
	t.Helper()
	return a.Call("GET", "/me/wallet", who.Access, nil).Expect(t, 200, "").Data["pendingKobo"].(float64)
}

func TestVendorProfileAndCatalogue(t *testing.T) {
	a := testapp.New(t)
	ada := a.SignUp("Ada")
	host := a.SignUp("Host")

	a.Call("GET", "/me/vendor", ada.Access, nil).Expect(t, 404, "VENDOR_NOT_FOUND")
	a.Call("PUT", "/me/vendor", ada.Access, map[string]any{"name": "Ada's Kitchen", "categories": []string{"weapons"}}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("PUT", "/me/vendor", ada.Access, map[string]any{"name": "Ada's Kitchen", "categories": []string{"food"},
		"logoUrl": "https://example.com/logo.png"}).Expect(t, 400, "VALIDATION_FAILED")
	// Unique, so other runs' vendors don't show up in the search below.
	name := fmt.Sprintf("Zuri Grill %d", time.Now().UnixNano()%1_000_000_000)
	saved := a.Call("PUT", "/me/vendor", ada.Access, map[string]any{"name": name, "bio": "Suya and small chops", "city": "Lagos",
		"categories": []string{"food", "drinks", "food"}, "logoUrl": picture, "instagram": "@adaskitchen"}).Expect(t, 200, "").Data["vendor"].(map[string]any)
	if saved["instagram"] != "adaskitchen" || len(saved["categories"].([]any)) != 2 {
		t.Fatalf("vendor: %v", saved)
	}

	// A made-to-order item ignores stock; ready stock counts it per option.
	suya := a.Call("POST", "/me/vendor/items", ada.Access, map[string]any{"kind": "made_to_order", "name": "Beef suya", "priceKobo": 250000,
		"variants": []map[string]any{{"name": "Regular", "stock": 5}}}).Expect(t, 201, "").Data["item"].(map[string]any)
	if v := suya["variants"].([]any)[0].(map[string]any); v["stock"] != nil {
		t.Fatalf("food doesn't count stock: %v", v)
	}
	tee := a.Call("POST", "/me/vendor/items", ada.Access, map[string]any{"kind": "ready_stock", "name": "Logo tee", "priceKobo": 1500000,
		"variants": []map[string]any{{"name": "M", "stock": 10}, {"name": "L", "stock": 4}}}).Expect(t, 201, "").Data["item"].(map[string]any)
	if v := tee["variants"].([]any); len(v) != 2 || v[1].(map[string]any)["stock"] != float64(4) {
		t.Fatalf("tee: %v", tee)
	}
	a.Call("POST", "/me/vendor/items", ada.Access, map[string]any{"kind": "ready_stock", "name": "Tee", "priceKobo": 1500000,
		"variants": []map[string]any{{"name": "M"}, {"name": "m"}}}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("POST", "/me/vendor/items", ada.Access, map[string]any{"kind": "potion", "name": "X", "priceKobo": 100000}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("PATCH", "/me/vendor/items/"+tee["id"].(string), ada.Access, map[string]any{"kind": "ready_stock", "name": "Logo tee", "priceKobo": 1200000,
		"variants": []map[string]any{{"name": "M", "stock": 8}}}).Expect(t, 200, "")
	// Someone else's item isn't theirs to change.
	becomeVendor(t, a, host, "Host Bites")
	a.Call("PATCH", "/me/vendor/items/"+tee["id"].(string), host.Access, map[string]any{"kind": "ready_stock", "name": "Mine", "priceKobo": 100000}).Expect(t, 404, "ITEM_NOT_FOUND")
	a.Call("DELETE", "/me/vendor/items/"+suya["id"].(string), ada.Access, nil).Expect(t, 200, "")
	mine := a.Call("GET", "/me/vendor", ada.Access, nil).Expect(t, 200, "").Data
	if items := mine["items"].([]any); len(items) != 1 || items[0].(map[string]any)["priceKobo"] != float64(1200000) {
		t.Fatalf("catalogue: %v", mine["items"])
	}

	// The directory: by name and category; the shortlist sticks per organiser.
	// Close names from other runs share the test database, so only the best
	// match is checked.
	found := a.Call("GET", "/vendors?q="+url.QueryEscape(name)+"&category=food", host.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(found) == 0 || found[0].(map[string]any)["name"] != name {
		t.Fatalf("directory: %v", found)
	}
	a.Call("GET", "/vendors?category=weapons", host.Access, nil).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("PUT", "/vendors/"+saved["id"].(string)+"/shortlist", host.Access, nil).Expect(t, 200, "")
	if list := a.Call("GET", "/vendors?shortlisted=true", host.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(list) != 1 {
		t.Fatalf("shortlist: %v", list)
	}
	profile := a.Call("GET", "/vendors/"+saved["id"].(string), host.Access, nil).Expect(t, 200, "").Data
	if profile["vendor"].(map[string]any)["shortlisted"] != true || len(profile["items"].([]any)) != 1 {
		t.Fatalf("profile: %v", profile)
	}
	a.Call("DELETE", "/vendors/"+saved["id"].(string)+"/shortlist", host.Access, nil).Expect(t, 200, "")
	a.Call("GET", "/vendors", "", nil).Expect(t, 401, "UNAUTHORIZED")
}

func TestAStallFromInvitationToPaidAndWithdrawn(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	ada := a.SignUp("Ada")
	stranger := a.SignUp("Stranger")
	eventID := publish(t, a, host)
	vendorID := becomeVendor(t, a, ada, "Ada's Kitchen")

	// Only the organiser plans, and a plan comes before invitations.
	a.Call("GET", "/events/"+eventID+"/stall-plan", stranger.Access, nil).Expect(t, 404, "EVENT_NOT_FOUND")
	a.Call("POST", "/events/"+eventID+"/stalls", host.Access, map[string]any{"vendorId": vendorID, "stallTypeId": vendorID}).Expect(t, 409, "NO_STALL_PLAN")
	a.Call("PUT", "/events/"+eventID+"/stall-plan", host.Access, map[string]any{"payBy": time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"types": []map[string]any{{"name": "Food", "category": "food", "feeKobo": 5000000, "quantity": 2}}}).Expect(t, 400, "VALIDATION_FAILED") // after the event starts
	saved := plan(t, a, host, eventID, false, map[string]any{"name": "Food stall", "category": "food", "feeKobo": 5000000, "quantity": 2, "includes": "Table and a power point"})
	food := saved["types"].([]any)[0].(map[string]any)
	// ₦50,000 to the organiser; the vendor pays ₦52,600 (Vera's 5% + ₦100 on top).
	if food["veraFeeKobo"] != float64(260000) || food["vendorPaysKobo"] != float64(5260000) || food["left"] != float64(2) {
		t.Fatalf("plan: %v", food)
	}
	if got := vendors.VeraFee(5000000); got != 260000 {
		t.Fatalf("VeraFee: %d", got)
	}

	invited := stall(a.Call("POST", "/events/"+eventID+"/stalls", host.Access, map[string]any{
		"vendorId": vendorID, "stallTypeId": food["id"], "note": "We'd love your suya at the gate."}).Expect(t, 201, ""))
	if invited["status"] != "invited" || invited["role"] != "organizer" || youCan(invited)[0] != "cancel" {
		t.Fatalf("invited: %v", invited)
	}
	a.Call("POST", "/events/"+eventID+"/stalls", host.Access, map[string]any{"vendorId": vendorID, "stallTypeId": food["id"]}).Expect(t, 409, "ALREADY_IN_TOUCH")
	id := invited["id"].(string)

	// The vendor sees it, with the full price; strangers don't.
	a.Call("GET", "/stalls/"+id, stranger.Access, nil).Expect(t, 404, "STALL_NOT_FOUND")
	seen := stall(a.Call("GET", "/stalls/"+id, ada.Access, nil).Expect(t, 200, ""))
	if seen["role"] != "vendor" || seen["price"].(map[string]any)["totalKobo"] != float64(5260000) {
		t.Fatalf("vendor's view: %v", seen)
	}
	if inbox := a.Call("GET", "/me/vendor/stalls", ada.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(inbox) != 1 {
		t.Fatalf("vendor's list: %v", inbox)
	}
	// The organiser can't accept for them, nor the vendor approve themselves.
	a.Call("POST", "/stalls/"+id+"/accept", host.Access, nil).Expect(t, 409, "WRONG_STAGE")
	a.Call("POST", "/stalls/"+id+"/approve", ada.Access, nil).Expect(t, 409, "WRONG_STAGE")
	accepted := stall(a.Call("POST", "/stalls/"+id+"/accept", ada.Access, nil).Expect(t, 200, ""))
	if accepted["status"] != "awaiting_payment" || youCan(accepted)[0] != "pay" {
		t.Fatalf("accepted: %v", accepted)
	}
	// With a vendor asked to pay it, the fee can't change under them.
	a.Call("PUT", "/events/"+eventID+"/stall-plan", host.Access, map[string]any{"payBy": time.Now().Add(7 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"types": []map[string]any{{"id": food["id"], "name": "Food stall", "category": "food", "feeKobo": 6000000, "quantity": 2}}}).Expect(t, 409, "FEE_LOCKED")

	a.Call("POST", "/stalls/"+id+"/pay", host.Access, nil).Expect(t, 404, "STALL_NOT_FOUND")
	paying := stall(a.Call("POST", "/stalls/"+id+"/pay", ada.Access, nil).Expect(t, 200, ""))
	payment := paying["payment"].(map[string]any)
	if payment["status"] != "pending" || payment["amountKobo"] != float64(5260000) || payment["authorizationUrl"] == nil {
		t.Fatalf("paying: %v", paying)
	}
	// Asking again while paying gives the same payment.
	if again := stall(a.Call("POST", "/stalls/"+id+"/pay", ada.Access, nil).Expect(t, 200, "")); again["payment"].(map[string]any)["id"] != payment["id"] {
		t.Fatal("a second pay started another payment")
	}

	// Paid, confirmed by the webhook: the fee waits in the organiser's pending balance.
	a.Paystack.Pay(payment["reference"].(string))
	body, signature := a.Paystack.Webhook(payment["reference"].(string))
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": signature}).Expect(t, 200, "")
	confirmed := stall(a.Call("GET", "/stalls/"+id, ada.Access, nil).Expect(t, 200, ""))
	if confirmed["status"] != "confirmed" || confirmed["payment"].(map[string]any)["status"] != "paid" || youCan(confirmed)[0] != "withdraw" {
		t.Fatalf("confirmed: %v", confirmed)
	}
	if got := pending(t, a, host); got != 5000000 {
		t.Fatalf("organiser pending %v, want the full ₦50,000", got)
	}
	var veraNet, processor int64
	ctx := context.Background()
	a.Pool.QueryRow(ctx, `SELECT COALESCE(sum(CASE WHEN to_account = 'vera' THEN amount_kobo WHEN from_account = 'vera' THEN -amount_kobo END), 0),
		(SELECT processor_fee_kobo FROM stall_payments WHERE id = $1) FROM ledger_entries WHERE stall_payment_id = $1`, payment["id"]).Scan(&veraNet, &processor)
	if processor <= 0 || veraNet != 260000-processor {
		t.Fatalf("Vera keeps its fee less Paystack's: net %d, processor %d", veraNet, processor)
	}
	if left := plan(t, a, host, eventID, false, map[string]any{"id": food["id"], "name": "Food stall", "category": "food", "feeKobo": 5000000, "quantity": 2})["types"].([]any)[0].(map[string]any)["left"]; left != float64(1) {
		t.Fatalf("stalls left after one paid: %v", left)
	}

	// The vendor withdraws: everything back but what Paystack kept, so Vera is whole.
	withdrawn := stall(a.Call("POST", "/stalls/"+id+"/withdraw", ada.Access, map[string]any{"reason": "Family emergency"}).Expect(t, 200, ""))
	if withdrawn["status"] != "withdrawn" || withdrawn["payment"].(map[string]any)["refundKobo"] != float64(5260000-processor) {
		t.Fatalf("withdrawn: %v", withdrawn)
	}
	if sent, err := a.Vendors.SendRefunds(ctx); err != nil || sent != 1 || a.Paystack.RefundedFor(payment["reference"].(string)) != 5260000-processor {
		t.Fatalf("refund sent %d (%v), Paystack saw %d", sent, err, a.Paystack.RefundedFor(payment["reference"].(string)))
	}
	if got := pending(t, a, host); got != 0 {
		t.Fatalf("organiser pending after the refund: %v", got)
	}
	a.Pool.QueryRow(ctx, `SELECT COALESCE(sum(CASE WHEN to_account = 'vera' THEN amount_kobo WHEN from_account = 'vera' THEN -amount_kobo END), 0)
		FROM ledger_entries WHERE stall_payment_id = $1`, payment["id"]).Scan(&veraNet)
	if veraNet != 0 {
		// Vera took its fee, paid Paystack out of it, and returned the rest:
		// it ends at zero, and the vendor bore Paystack's charge.
		t.Fatalf("Vera's net after a withdrawal: %d, want 0", veraNet)
	}
}

func TestRequestsFreeStallsAndTheLastStall(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	eventID := publish(t, a, host)
	adaVendor := becomeVendor(t, a, ada, "Ada's Kitchen")
	bayoVendor := becomeVendor(t, a, bayo, "Bayo Threads")

	saved := plan(t, a, host, eventID, false,
		map[string]any{"name": "Market stall", "category": "fashion", "feeKobo": 2000000, "quantity": 1},
		map[string]any{"name": "Community table", "category": "other", "feeKobo": 0, "quantity": 5})
	market := saved["types"].([]any)[0].(map[string]any)
	community := saved["types"].([]any)[1].(map[string]any)

	// Requests only when the organiser takes them.
	a.Call("POST", "/events/"+eventID+"/stall-requests", ada.Access, map[string]any{"stallTypeId": market["id"]}).Expect(t, 409, "REQUESTS_CLOSED")
	plan(t, a, host, eventID, true, map[string]any{"id": market["id"], "name": "Market stall", "category": "fashion", "feeKobo": 2000000, "quantity": 1},
		map[string]any{"id": community["id"], "name": "Community table", "category": "other", "feeKobo": 0, "quantity": 5})
	if open := a.Call("GET", "/vendor-events", ada.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(open) == 0 {
		t.Fatal("the event should be open to requests")
	}
	// Organisers don't see their own events as somewhere to ask.
	for _, item := range a.Call("GET", "/vendor-events", host.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
		if item.(map[string]any)["id"] == eventID {
			t.Fatal("the host shouldn't be offered their own event")
		}
	}
	a.Call("GET", "/vendor-events/"+eventID, host.Access, nil).Expect(t, 404, "EVENT_NOT_FOUND")
	a.Call("POST", "/events/"+eventID+"/stall-requests", host.Access, map[string]any{"stallTypeId": market["id"]}).Expect(t, 404, "VENDOR_NOT_FOUND")

	// The event as a vendor sees it: what each stall costs them, not the organiser's numbers.
	page := a.Call("GET", "/vendor-events/"+eventID, ada.Access, nil).Expect(t, 200, "").Data
	offered := page["stalls"].([]any)
	if len(offered) != 2 || page["stallId"] != nil || page["hostName"] != "Host" {
		t.Fatalf("vendor event page: %v", page)
	}
	if first := offered[0].(map[string]any); first["vendorPaysKobo"] != float64(2000000+110000) || first["left"] != float64(1) || first["quantity"] != nil {
		t.Fatalf("offered stall: %v", first)
	}

	// A request approved onto a free stall is confirmed at once.
	requested := stall(a.Call("POST", "/events/"+eventID+"/stall-requests", ada.Access, map[string]any{
		"stallTypeId": market["id"], "pitch": "Suya from 6pm"}).Expect(t, 201, ""))
	if requested["status"] != "requested" || youCan(requested)[0] != "withdraw" {
		t.Fatalf("requested: %v", requested)
	}
	if page := a.Call("GET", "/vendor-events/"+eventID, ada.Access, nil).Expect(t, 200, "").Data; page["stallId"] != requested["id"] {
		t.Fatalf("the page should point Ada to her request: %v", page)
	}
	approved := stall(a.Call("POST", "/stalls/"+requested["id"].(string)+"/approve", host.Access, map[string]any{"stallTypeId": community["id"]}).Expect(t, 200, ""))
	if approved["status"] != "confirmed" || approved["stallType"].(map[string]any)["id"] != community["id"] || approved["payment"] != nil {
		t.Fatalf("approved onto a free table: %v", approved)
	}

	// Two vendors due to pay for the last market stall: whoever holds it first gets it.
	first := stall(a.Call("POST", "/events/"+eventID+"/stalls", host.Access, map[string]any{"vendorId": bayoVendor, "stallTypeId": market["id"]}).Expect(t, 201, ""))
	a.Call("POST", "/stalls/"+first["id"].(string)+"/accept", bayo.Access, nil).Expect(t, 200, "")
	// Ada already has a table here, so she can't be invited to a second stall.
	a.Call("POST", "/events/"+eventID+"/stalls", host.Access, map[string]any{"vendorId": adaVendor, "stallTypeId": market["id"]}).Expect(t, 409, "ALREADY_IN_TOUCH")
	carol := a.SignUp("Carol")
	carolVendor := becomeVendor(t, a, carol, "Carol Prints")
	third := stall(a.Call("POST", "/events/"+eventID+"/stalls", host.Access, map[string]any{"vendorId": carolVendor, "stallTypeId": market["id"]}).Expect(t, 201, ""))
	a.Call("POST", "/stalls/"+third["id"].(string)+"/accept", carol.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/stalls/"+first["id"].(string)+"/pay", bayo.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/stalls/"+third["id"].(string)+"/pay", carol.Access, nil).Expect(t, 409, "STALLS_FULL")

	// A hold nobody pays for runs out and the stall comes back.
	ctx := context.Background()
	a.Pool.Exec(ctx, "UPDATE stall_payments SET expires_at = now() - interval '1 minute' WHERE stall_id = $1", first["id"])
	if released, err := a.Vendors.ExpireHolds(ctx); err != nil || released < 1 {
		t.Fatalf("expired holds %d (%v)", released, err)
	}
	a.Call("POST", "/stalls/"+third["id"].(string)+"/pay", carol.Access, nil).Expect(t, 200, "")

	// An invitation past its pay-by date closes.
	a.Pool.Exec(ctx, "UPDATE stalls SET pay_by = now() - interval '1 minute' WHERE id = $1", first["id"])
	a.Call("POST", "/stalls/"+first["id"].(string)+"/pay", bayo.Access, nil).Expect(t, 409, "PAY_BY_PASSED")
	if closed, err := a.Vendors.ExpireStalls(ctx); err != nil || closed < 1 {
		t.Fatalf("expired stalls %d (%v)", closed, err)
	}
	if st := stall(a.Call("GET", "/stalls/"+first["id"].(string), host.Access, nil).Expect(t, 200, "")); st["status"] != "expired" {
		t.Fatalf("after its pay-by date: %v", st)
	}
	// The organiser's list has everyone.
	if all := a.Call("GET", "/events/"+eventID+"/stalls", host.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(all) != 3 {
		t.Fatalf("event's stalls: %d", len(all))
	}
	a.Call("GET", "/events/"+eventID+"/stalls", ada.Access, nil).Expect(t, 404, "EVENT_NOT_FOUND")
}

func TestRemovedStallsCalledOffEventsAndSettling(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	ada := a.SignUp("Ada")
	bayo := a.SignUp("Bayo")
	ctx := context.Background()
	eventID := publish(t, a, host)
	food := plan(t, a, host, eventID, false, map[string]any{"name": "Food stall", "category": "food", "feeKobo": 1000000, "quantity": 5})["types"].([]any)[0].(map[string]any)

	confirm := func(who testapp.SignedIn, name string) (string, string, int64) {
		vendorID := becomeVendor(t, a, who, name)
		id := stall(a.Call("POST", "/events/"+eventID+"/stalls", host.Access, map[string]any{"vendorId": vendorID, "stallTypeId": food["id"]}).Expect(t, 201, ""))["id"].(string)
		a.Call("POST", "/stalls/"+id+"/accept", who.Access, nil).Expect(t, 200, "")
		reference := stall(a.Call("POST", "/stalls/"+id+"/pay", who.Access, nil).Expect(t, 200, ""))["payment"].(map[string]any)["reference"].(string)
		a.Paystack.Pay(reference)
		a.Call("POST", "/stalls/"+id+"/verify", who.Access, nil).Expect(t, 200, "")
		var processor int64
		a.Pool.QueryRow(ctx, "SELECT processor_fee_kobo FROM stall_payments WHERE payment_reference = $1", reference).Scan(&processor)
		return id, reference, processor
	}
	adaStall, adaRef, adaFee := confirm(ada, "Ada's Kitchen")
	_, bayoRef, bayoFee := confirm(bayo, "Bayo Grills")
	if got := pending(t, a, host); got != 2000000 {
		t.Fatalf("two paid stalls pending: %v", got)
	}

	// The organiser removes one: the vendor gets it all back; the organiser covers Paystack's fee.
	removed := stall(a.Call("POST", "/stalls/"+adaStall+"/remove", host.Access, map[string]any{"reason": "Space changed"}).Expect(t, 200, ""))
	if removed["status"] != "removed" || removed["payment"].(map[string]any)["refundKobo"] != float64(1060000) {
		t.Fatalf("removed: %v", removed)
	}
	if sent, err := a.Vendors.SendRefunds(ctx); err != nil || sent != 1 || a.Paystack.RefundedFor(adaRef) != 1060000 {
		t.Fatalf("refund %d (%v)", sent, err)
	}
	if got := pending(t, a, host); got != float64(1000000-adaFee) {
		t.Fatalf("organiser pending after removing: %v, want ₦10,000 less Paystack's %d", got, adaFee)
	}

	// The event is called off: Bayo's stall closes and is refunded in full.
	a.Pool.Exec(ctx, "UPDATE events SET status = 'cancelled' WHERE id = $1", eventID)
	if closed, err := a.Vendors.CloseCalledOffEvents(ctx); err != nil || closed != 1 {
		t.Fatalf("closed %d (%v)", closed, err)
	}
	if sent, err := a.Vendors.SendRefunds(ctx); err != nil || sent != 1 || a.Paystack.RefundedFor(bayoRef) != 1060000 {
		t.Fatalf("called-off refund %d (%v)", sent, err)
	}
	if got := pending(t, a, host); got != float64(-adaFee-bayoFee) {
		t.Fatalf("organiser after both refunds: %v", got)
	}

	// Settling: a paid stall at an event that's over moves to available.
	other := publish(t, a, host)
	t2 := plan(t, a, host, other, false, map[string]any{"name": "Food stall", "category": "food", "feeKobo": 1000000, "quantity": 5})["types"].([]any)[0].(map[string]any)
	carol := a.SignUp("Carol")
	carolVendor := becomeVendor(t, a, carol, "Carol Prints")
	id := stall(a.Call("POST", "/events/"+other+"/stalls", host.Access, map[string]any{"vendorId": carolVendor, "stallTypeId": t2["id"]}).Expect(t, 201, ""))["id"].(string)
	a.Call("POST", "/stalls/"+id+"/accept", carol.Access, nil).Expect(t, 200, "")
	reference := stall(a.Call("POST", "/stalls/"+id+"/pay", carol.Access, nil).Expect(t, 200, ""))["payment"].(map[string]any)["reference"].(string)
	a.Paystack.Pay(reference)
	a.Call("POST", "/stalls/"+id+"/verify", carol.Access, nil).Expect(t, 200, "")
	// Once it's started, nobody can pull out.
	a.Pool.Exec(ctx, "UPDATE event_occurrences SET starts_at = now() - interval '6 hours', ends_at = now() - interval '1 hour' WHERE event_id = $1", other)
	a.Call("POST", "/stalls/"+id+"/withdraw", carol.Access, nil).Expect(t, 409, "EVENT_STARTED")
	a.Call("POST", "/stalls/"+id+"/remove", host.Access, nil).Expect(t, 409, "EVENT_STARTED")
	if settled, err := a.Vendors.SettleFees(0)(ctx); err != nil || settled != 1 {
		t.Fatalf("settled %d (%v)", settled, err)
	}
	if available := a.Call("GET", "/me/wallet", host.Access, nil).Expect(t, 200, "").Data["availableKobo"].(float64); available != 1000000 {
		t.Fatalf("available after settling: %v", available)
	}
}

// A reason is optional wherever one is asked for.
func TestClosingAStallWithoutAReason(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	ada := a.SignUp("Ada")
	eventID := publish(t, a, host)
	vendorID := becomeVendor(t, a, ada, "Ada's Kitchen")
	saved := plan(t, a, host, eventID, true, map[string]any{"name": "Food stall", "category": "food", "feeKobo": 1000000, "quantity": 3})
	typeID := saved["types"].([]any)[0].(map[string]any)["id"]
	invite := func() string {
		return "/stalls/" + stall(a.Call("POST", "/events/"+eventID+"/stalls", host.Access, map[string]any{"vendorId": vendorID, "stallTypeId": typeID}).Expect(t, 201, ""))["id"].(string)
	}
	request := func() string {
		return "/stalls/" + stall(a.Call("POST", "/events/"+eventID+"/stall-requests", ada.Access, map[string]any{"stallTypeId": typeID}).Expect(t, 201, ""))["id"].(string)
	}
	a.Call("POST", invite()+"/decline", ada.Access, nil).Expect(t, 200, "")
	a.Call("POST", invite()+"/cancel", host.Access, nil).Expect(t, 200, "")
	a.Call("POST", request()+"/decline", host.Access, nil).Expect(t, 200, "")
	a.Call("POST", request()+"/withdraw", ada.Access, nil).Expect(t, 200, "")
}

func TestStallRemindersAndClosingNotices(t *testing.T) {
	a := testapp.New(t)
	ctx := context.Background()
	host := a.SignUp("Host")
	ada := a.SignUp("Ada")
	eventID := publish(t, a, host)
	vendorID := becomeVendor(t, a, ada, "Ada's Kitchen")
	saved := plan(t, a, host, eventID, false, map[string]any{"name": "Food stall", "category": "food", "feeKobo": 1000000, "quantity": 3})
	typeID := saved["types"].([]any)[0].(map[string]any)["id"]
	id := stall(a.Call("POST", "/events/"+eventID+"/stalls", host.Access, map[string]any{"vendorId": vendorID, "stallTypeId": typeID}).Expect(t, 201, ""))["id"].(string)

	told := func(who testapp.SignedIn) []string {
		out := []string{}
		for _, n := range a.Call("GET", "/me/notifications", who.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
			out = append(out, n.(map[string]any)["title"].(string))
		}
		return out
	}
	// The job covers the whole test database, so this vendor's inbox says
	// what went to them.
	remind := func() {
		t.Helper()
		if _, err := a.Vendors.SendPayByReminders(ctx); err != nil {
			t.Fatal(err)
		}
	}
	move := func(payBy, created string) {
		t.Helper()
		if _, err := a.Pool.Exec(ctx, "UPDATE stalls SET pay_by = now() + $2::text::interval, created_at = now() - $3::text::interval WHERE id = $1", id, payBy, created); err != nil {
			t.Fatal(err)
		}
	}
	remind() // seven days to go
	if got := told(ada); len(got) != 1 {
		t.Fatalf("too early to remind: %v", got)
	}
	move("2 days", "1 hour") // invited after the three-day mark
	remind()
	if got := told(ada); len(got) != 1 {
		t.Fatalf("a late invitation isn't a reminder yet: %v", got)
	}
	move("2 days", "5 days")
	remind()
	remind()
	if got := told(ada); len(got) != 2 {
		t.Fatalf("one reminder at three days: %v", got)
	}
	a.Call("POST", "/stalls/"+id+"/accept", ada.Access, nil).Expect(t, 200, "")
	move("12 hours", "5 days")
	remind()
	remind()
	if got := told(ada); len(got) != 3 || !strings.HasPrefix(got[0], "Pay for your stall by") {
		t.Fatalf("a second, to pay, the day before: %v", got)
	}

	move("-1 minute", "5 days")
	if _, err := a.Vendors.ExpireStalls(ctx); err != nil {
		t.Fatal(err)
	}
	if got := told(ada); len(got) != 4 || got[0] != "Your stall at Stall Night closed" {
		t.Fatalf("the vendor hears it closed: %v", got)
	}
	if got := told(host); got[0] != "Ada's Kitchen didn't pay in time" {
		t.Fatalf("so does the organiser: %v", got)
	}
}
