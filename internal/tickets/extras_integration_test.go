//go:build integration

package tickets_test

import (
	"context"
	"strings"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

func addOnsOf(t *testing.T, r testapp.Response) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, a := range r.Data["addOns"].([]any) {
		out = append(out, a.(map[string]any))
	}
	return out
}

func variantID(addOn map[string]any, i int) string {
	return addOn["variants"].([]any)[i].(map[string]any)["id"].(string)
}

func TestAddOns(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	mallory := a.SignUp("Mallory")
	e := newEvent(t, a, host, []map[string]any{{"name": "Entry", "priceKobo": 0, "quantity": 50}}, nil)

	set := a.Call("PUT", "/events/"+e.id+"/add-ons", host.Access, map[string]any{"addOns": []map[string]any{
		{"name": "Parking", "priceKobo": 200000, "redemption": "desk", "location": "Gate B", "variants": []map[string]any{{"name": "", "stock": 2}}},
		{"name": "Shirt", "priceKobo": 1000000, "maxPerTicket": 2, "variants": []map[string]any{{"name": "M", "stock": 10}, {"name": "L", "stock": 10}}},
	}}).Expect(t, 200, "")
	addOns := addOnsOf(t, set)
	parking, shirtM := variantID(addOns[0], 0), variantID(addOns[1], 0)
	a.Call("PUT", "/events/"+e.id+"/add-ons", mallory.Access, map[string]any{"addOns": []any{}}).Expect(t, 403, "FORBIDDEN")

	// The page shows them with what's left for the date.
	page := a.Call("GET", "/events/"+e.id, "", nil).Expect(t, 200, "")
	if extras := page.Data["addOns"].([]any); len(extras) != 2 || extras[0].(map[string]any)["variants"].([]any)[0].(map[string]any)["remaining"] != float64(2) {
		t.Fatalf("page add-ons: %v", extras)
	}
	if page.Queries != 1 {
		t.Fatalf("the event page took %d queries", page.Queries)
	}

	// A free ticket with paid extras is a paid order: extras priced by the
	// server with Vera's fee absorbed by the organizer.
	o := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{
		"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 1,
		"addOns": []map[string]any{{"variantId": parking, "quantity": 1}, {"variantId": shirtM, "quantity": 2}},
	}).Expect(t, 201, ""))
	if o["status"] != "pending" || o["totalKobo"] != float64(2200000) || len(o["addOns"].([]any)) != 2 {
		t.Fatalf("order with extras: %v", o)
	}
	// Over the per-ticket limit, or not this event's: refused.
	a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0],
		"addOns": []map[string]any{{"variantId": shirtM, "quantity": 3}}}).Expect(t, 400, "VALIDATION_FAILED")
	other := newEvent(t, a, host, []map[string]any{{"name": "X", "priceKobo": 0, "quantity": 5}}, nil)
	a.Call("POST", "/events/"+other.id+"/checkout", fan.Access, map[string]any{"dateId": other.dateID, "tierId": other.tiers[0],
		"addOns": []map[string]any{{"variantId": parking, "quantity": 1}}}).Expect(t, 400, "VALIDATION_FAILED")

	// Extras sell out on their own; the seats a failed checkout tried to take go back.
	a.Call("POST", "/events/"+e.id+"/checkout", mallory.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0],
		"addOns": []map[string]any{{"variantId": parking, "quantity": 1}}}).Expect(t, 201, "")
	a.Call("POST", "/events/"+e.id+"/checkout", mallory.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0],
		"addOns": []map[string]any{{"variantId": parking, "quantity": 1}}}).Expect(t, 409, "ADD_ON_SOLD_OUT")
	if left := remaining(t, a, e, e.dateID, 0); left != 48 {
		t.Fatalf("seats after a failed extras checkout: %v (want 48)", left)
	}

	// Paying converts everything; the order shows its extras.
	a.Paystack.Pay(o["payment"].(map[string]any)["reference"].(string))
	paid := order(a.Call("POST", "/orders/"+o["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, ""))
	if paid["status"] != "paid" || len(paid["addOns"].([]any)) != 2 {
		t.Fatalf("paid with extras: %v", paid)
	}

	// Something ordered can't be removed, only switched off; stock can't drop below what's gone.
	a.Call("PUT", "/events/"+e.id+"/add-ons", host.Access, map[string]any{"addOns": []any{}}).Expect(t, 409, "ADD_ON_ORDERED")
	a.Call("PUT", "/events/"+e.id+"/add-ons", host.Access, map[string]any{"addOns": []map[string]any{
		{"id": addOns[0]["id"], "name": "Parking", "priceKobo": 200000, "variants": []map[string]any{{"id": parking, "name": "", "stock": 1}}},
		{"id": addOns[1]["id"], "name": "Shirt", "priceKobo": 1000000, "maxPerTicket": 2, "active": false,
			"variants": []map[string]any{{"id": shirtM, "name": "M", "stock": 1}, {"id": variantID(addOns[1], 1), "name": "L", "stock": 10}}},
	}}).Expect(t, 409, "STOCK_TAKEN")
}

func TestPromoCodes(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	other := a.SignUp("Other")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 50}}, map[string]any{"feeMode": "passed_on"})

	a.Call("POST", "/events/"+e.id+"/promo-codes", host.Access, map[string]any{
		"name": "Friends", "code": "friends20", "discountType": "percent", "discountValue": 20, "maxUses": 1,
	}).Expect(t, 201, "")
	a.Call("POST", "/events/"+e.id+"/promo-codes", host.Access, map[string]any{
		"name": "Dupe", "code": "FRIENDS20", "discountType": "fixed", "discountValue": 100000,
	}).Expect(t, 409, "PROMO_TAKEN")
	a.Call("POST", "/events/"+e.id+"/promo-codes", fan.Access, map[string]any{
		"name": "Mine", "code": "FREE", "discountType": "percent", "discountValue": 100,
	}).Expect(t, 403, "FORBIDDEN")

	// A private code never shows on the page.
	if promos := a.Call("GET", "/events/"+e.id, "", nil).Expect(t, 200, "").Data["publicPromos"].([]any); len(promos) != 0 {
		t.Fatalf("a private code leaked: %v", promos)
	}

	// Preview, then buy: 20% off ₦10,000 is ₦8,000, plus Vera's 5% on the full price and ₦100 (₦600).
	check := a.Call("POST", "/events/"+e.id+"/promo-codes/check", fan.Access, map[string]any{"code": "Friends20", "tierId": e.tiers[0]}).Expect(t, 200, "")
	if unit := check.Data["unitPrice"].(map[string]any); unit["totalKobo"] != float64(860000) || unit["discountKobo"] != float64(200000) {
		t.Fatalf("preview: %v", unit)
	}
	o := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{
		"dateId": e.dateID, "tierId": e.tiers[0], "promoCode": "friends20",
	}).Expect(t, 201, ""))
	if o["totalKobo"] != float64(860000) {
		t.Fatalf("discounted order: %v", o["totalKobo"])
	}

	// One use only: the next buyer is turned away.
	a.Call("POST", "/events/"+e.id+"/checkout", other.Access, map[string]any{
		"dateId": e.dateID, "tierId": e.tiers[0], "promoCode": "FRIENDS20",
	}).Expect(t, 409, "PROMO_USED_UP")
	a.Call("POST", "/events/"+e.id+"/checkout", other.Access, map[string]any{
		"dateId": e.dateID, "tierId": e.tiers[0], "promoCode": "NOPE",
	}).Expect(t, 400, "PROMO_INVALID")

	// The fan walks away: the hold runs out and the code's use comes back.
	a.Pool.Exec(context.Background(), "UPDATE orders SET expires_at = now() - interval '1 second' WHERE id = $1", o["id"])
	a.Tickets.ExpireHolds(context.Background())
	a.Call("POST", "/events/"+e.id+"/checkout", other.Access, map[string]any{
		"dateId": e.dateID, "tierId": e.tiers[0], "promoCode": "FRIENDS20",
	}).Expect(t, 201, "")

	// A used code can't be deleted or have its uses cut below what's used.
	codes := a.Call("GET", "/events/"+e.id+"/promo-codes", host.Access, nil).Expect(t, 200, "").Data["promoCodes"].([]any)
	promoID := codes[0].(map[string]any)["id"].(string)
	a.Call("DELETE", "/events/"+e.id+"/promo-codes/"+promoID, host.Access, nil).Expect(t, 409, "PROMO_USED")
	a.Call("PATCH", "/events/"+e.id+"/promo-codes/"+promoID, host.Access, map[string]any{"active": false}).Expect(t, 200, "")
}

func TestUpgradingATicket(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{
		{"name": "Regular", "priceKobo": 500000, "quantity": 10},
		{"name": "VIP", "priceKobo": 2000000, "quantity": 2},
	}, nil)
	bought := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 201, ""))
	a.Paystack.Pay(bought["payment"].(map[string]any)["reference"].(string))
	ticketID := order(a.Call("POST", "/orders/"+bought["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, ""))["ticketIds"].([]any)[0].(string)

	a.Call("POST", "/tickets/"+ticketID+"/upgrade", fan.Access, map[string]any{"tierId": e.tiers[0]}).Expect(t, 400, "VALIDATION_FAILED")
	up := order(a.Call("POST", "/tickets/"+ticketID+"/upgrade", fan.Access, map[string]any{"tierId": e.tiers[1]}).Expect(t, 201, ""))
	if up["kind"] != "upgrade" || up["totalKobo"] != float64(1500000) {
		t.Fatalf("upgrade order: %v", up)
	}
	a.Paystack.Pay(up["payment"].(map[string]any)["reference"].(string))
	a.Call("POST", "/orders/"+up["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, "")

	ticket := a.Call("GET", "/tickets/"+ticketID, fan.Access, nil).Expect(t, 200, "").Data["tickets"].([]any)[0].(map[string]any)
	if ticket["tierName"] != "VIP" || ticket["paidKobo"] != float64(2000000) {
		t.Fatalf("upgraded ticket: %v", ticket)
	}
	if regular, vip := remaining(t, a, e, e.dateID, 0), remaining(t, a, e, e.dateID, 1); regular != 10 || vip != 1 {
		t.Fatalf("seats after upgrading: regular %v, vip %v", regular, vip)
	}
	other := a.SignUp("Other")
	a.Call("POST", "/tickets/"+ticketID+"/upgrade", other.Access, map[string]any{"tierId": e.tiers[1]}).Expect(t, 404, "TICKET_NOT_FOUND")
}

func TestWaitlistAndReceipts(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	buyer := a.SignUp("Buyer")
	waiter := a.SignUp("Waiter")
	e := newEvent(t, a, host, []map[string]any{{"name": "Tiny", "priceKobo": 500000, "quantity": 1}}, nil)

	a.Call("POST", "/events/"+e.id+"/dates/"+e.dateID+"/waitlist", waiter.Access, nil).Expect(t, 409, "NOT_SOLD_OUT")
	held := order(a.Call("POST", "/events/"+e.id+"/checkout", buyer.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 201, ""))
	a.Call("POST", "/events/"+e.id+"/dates/"+e.dateID+"/waitlist", waiter.Access, nil).Expect(t, 200, "")
	if a.Call("GET", "/events/"+e.id, waiter.Access, nil).Expect(t, 200, "").Data["viewer"].(map[string]any)["onWaitlist"] != true {
		t.Fatal("the page should show the waiter is waiting")
	}

	// Your waitlists, with your place in line.
	second := a.SignUp("Second")
	a.Call("POST", "/events/"+e.id+"/dates/"+e.dateID+"/waitlist", second.Access, nil).Expect(t, 200, "")
	waitlists := func(who testapp.SignedIn) []any {
		r := a.Call("GET", "/me/waitlists", who.Access, nil).Expect(t, 200, "")
		if r.Queries > 3 {
			t.Fatalf("listing waitlists took %d queries", r.Queries)
		}
		return r.Data["items"].([]any)
	}
	inLine := waitlists(second)
	if len(inLine) != 1 || inLine[0].(map[string]any)["position"] != float64(2) || inLine[0].(map[string]any)["status"] != "waiting" ||
		inLine[0].(map[string]any)["eventId"] != e.id || inLine[0].(map[string]any)["dateId"] != e.dateID || inLine[0].(map[string]any)["eventName"] == "" {
		t.Fatalf("second in line: %v", inLine)
	}
	if first := waitlists(waiter); len(first) != 1 || first[0].(map[string]any)["position"] != float64(1) {
		t.Fatalf("first in line: %v", first)
	}
	if len(waitlists(buyer)) != 0 {
		t.Fatal("the buyer isn't waiting on anything")
	}
	a.Call("DELETE", "/events/"+e.id+"/dates/"+e.dateID+"/waitlist", second.Access, nil).Expect(t, 200, "")
	if len(waitlists(second)) != 0 {
		t.Fatal("leaving should take the date off the list")
	}

	// Nobody is told while the seat is taken.
	if told, _ := a.Tickets.NotifyWaitlists(context.Background()); told != 0 {
		t.Fatalf("told %d with no seats free", told)
	}
	// The buyer backs out; the waiter is told once.
	a.Call("POST", "/orders/"+held["id"].(string)+"/cancel", buyer.Access, nil).Expect(t, 200, "")
	if told, err := a.Tickets.NotifyWaitlists(context.Background()); err != nil || told < 1 {
		t.Fatalf("told %d (%v)", told, err)
	}
	if !strings.HasPrefix(a.Outbox.Last(t, waiter.Email).Subject, "Tickets are back") {
		t.Fatal("the waiter wasn't emailed")
	}
	if told := waitlists(waiter); len(told) != 1 || told[0].(map[string]any)["status"] != "notified" || told[0].(map[string]any)["position"] != nil {
		t.Fatalf("after being told: %v", told)
	}
	a.Outbox.Forget(waiter.Email)
	a.Tickets.NotifyWaitlists(context.Background())
	if a.Outbox.Has(waiter.Email) {
		t.Fatal("the waiter was told twice")
	}

	// The waiter buys; a receipt follows within a minute, once.
	o := order(a.Call("POST", "/events/"+e.id+"/checkout", waiter.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 201, ""))
	a.Paystack.Pay(o["payment"].(map[string]any)["reference"].(string))
	a.Call("POST", "/orders/"+o["id"].(string)+"/verify", waiter.Access, nil).Expect(t, 200, "")
	if _, err := a.Tickets.SendReceipts(context.Background()); err != nil {
		t.Fatal(err)
	}
	receipt := a.Outbox.Last(t, waiter.Email)
	if !strings.HasPrefix(receipt.Subject, "Your tickets for") || !strings.Contains(receipt.Text, "₦5,000") {
		t.Fatalf("receipt: %q %q", receipt.Subject, receipt.Text)
	}
	a.Outbox.Forget(waiter.Email)
	a.Tickets.SendReceipts(context.Background())
	if a.Outbox.Has(waiter.Email) {
		t.Fatal("a receipt went twice")
	}

	// Asking again: not straight after it went, not for someone else's order,
	// and after a few minutes it goes once more.
	receiptPath := "/orders/" + o["id"].(string) + "/receipt"
	a.Call("POST", receiptPath, waiter.Access, nil).Expect(t, 429, "RECEIPT_RECENTLY_SENT")
	a.Call("POST", receiptPath, buyer.Access, nil).Expect(t, 404, "ORDER_NOT_FOUND")
	a.Call("POST", "/orders/"+held["id"].(string)+"/receipt", buyer.Access, nil).Expect(t, 409, "ORDER_NOT_PAID")
	a.Pool.Exec(context.Background(), "UPDATE orders SET receipt_sent_at = now() - interval '10 minutes' WHERE id = $1", o["id"])
	a.Call("POST", receiptPath, waiter.Access, nil).Expect(t, 200, "")
	a.Tickets.SendReceipts(context.Background())
	if !strings.HasPrefix(a.Outbox.Last(t, waiter.Email).Subject, "Your tickets for") {
		t.Fatal("the receipt wasn't sent again")
	}

	// Both show in their payment history, newest first, a page at a time.
	history := a.Call("GET", "/me/orders?limit=1", buyer.Access, nil).Expect(t, 200, "")
	items := history.Data["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != held["id"] || items[0].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("buyer history: %v", history.Data)
	}
	mine := a.Call("GET", "/me/orders", waiter.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(mine) != 1 || mine[0].(map[string]any)["status"] != "paid" || mine[0].(map[string]any)["totalKobo"].(float64) < 500000 {
		t.Fatalf("waiter history: %v", mine)
	}
	a.Call("GET", "/me/orders?cursor=nonsense", waiter.Access, nil).Expect(t, 400, "VALIDATION_FAILED")
}
