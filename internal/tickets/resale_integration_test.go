//go:build integration

package tickets_test

import (
	"context"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

// buyPaid buys tickets and pays for them; it returns the order and its ticket ids.
func buyPaid(t *testing.T, a *testapp.App, fan testapp.SignedIn, e event, tier, quantity int) (map[string]any, []string) {
	t.Helper()
	o := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[tier], "quantity": quantity}).Expect(t, 201, ""))
	a.Paystack.Pay(o["payment"].(map[string]any)["reference"].(string))
	paid := order(a.Call("POST", "/orders/"+o["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, ""))
	var ids []string
	for _, id := range paid["ticketIds"].([]any) {
		ids = append(ids, id.(string))
	}
	return paid, ids
}

// payFor pays a pending order and confirms it.
func payFor(t *testing.T, a *testapp.App, who testapp.SignedIn, o map[string]any) map[string]any {
	t.Helper()
	a.Paystack.Pay(o["payment"].(map[string]any)["reference"].(string))
	return order(a.Call("POST", "/orders/"+o["id"].(string)+"/verify", who.Access, nil).Expect(t, 200, ""))
}

func pendingOf(t *testing.T, a *testapp.App, who testapp.SignedIn) float64 {
	t.Helper()
	return a.Call("GET", "/me/wallet", who.Access, nil).Expect(t, 200, "").Data["pendingKobo"].(float64)
}

func TestReselling(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	seller := a.SignUp("Seller")
	buyer := a.SignUp("Buyer")
	late := a.SignUp("Too Late")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 50}}, nil)
	_, tickets := buyPaid(t, a, seller, e, 0, 1)
	ticket := tickets[0]
	hostBefore := pendingOf(t, a, host)

	// The organizer's cap is 25% over the ₦10,000 paid.
	options := a.Call("GET", "/tickets/"+ticket+"/resale", seller.Access, nil).Expect(t, 200, "").Data
	if options["canList"] != true || options["maxPriceKobo"] != float64(1250000) || options["listing"] != nil {
		t.Fatalf("options: %v", options)
	}
	a.Call("PUT", "/tickets/"+ticket+"/resale", seller.Access, map[string]any{"priceKobo": 1300000}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("PUT", "/tickets/"+ticket+"/resale", buyer.Access, map[string]any{"priceKobo": 1200000}).Expect(t, 404, "TICKET_NOT_FOUND")
	listed := a.Call("PUT", "/tickets/"+ticket+"/resale", seller.Access, map[string]any{"priceKobo": 1200000}).Expect(t, 200, "").Data
	listing := listed["listing"].(map[string]any)
	// The buyer pays ₦12,000 + 5% + ₦100; the seller gets ₦12,000.
	if listing["priceKobo"] != float64(1200000) || listing["feeKobo"] != float64(70000) || listing["buyerPaysKobo"] != float64(1270000) {
		t.Fatalf("listing: %v", listing)
	}
	listingID := listing["id"].(string)
	// Repricing keeps the same listing.
	if again := a.Call("PUT", "/tickets/"+ticket+"/resale", seller.Access, map[string]any{"priceKobo": 1200000}).Expect(t, 200, "").Data["listing"].(map[string]any); again["id"] != listingID {
		t.Fatalf("repricing made a new listing: %v", again)
	}

	// Anyone can see it; it's marked for its seller.
	market := a.Call("GET", "/events/"+e.id+"/resale", "", nil).Expect(t, 200, "").Data["items"].([]any)
	if len(market) != 1 || market[0].(map[string]any)["buyerPaysKobo"] != float64(1270000) || market[0].(map[string]any)["mine"] != false {
		t.Fatalf("market: %v", market)
	}
	if mine := a.Call("GET", "/events/"+e.id+"/resale", seller.Access, nil).Expect(t, 200, "").Data["items"].([]any); mine[0].(map[string]any)["mine"] != true {
		t.Fatalf("seller's view: %v", mine)
	}

	// While it's up it can't be sent, and the seller can't buy it.
	a.Call("POST", "/tickets/"+ticket+"/send", seller.Access, map[string]any{"handle": a.SetHandle(buyer)}).Expect(t, 409, "TICKET_NOT_SENDABLE")
	a.Call("POST", "/resale/"+listingID+"/checkout", seller.Access, nil).Expect(t, 409, "OWN_LISTING")

	// One buyer pays; while they do, nobody else can.
	started := order(a.Call("POST", "/resale/"+listingID+"/checkout", buyer.Access, nil).Expect(t, 201, ""))
	if started["kind"] != "resale" || started["totalKobo"] != float64(1270000) {
		t.Fatalf("resale order: %v", started)
	}
	a.Call("POST", "/resale/"+listingID+"/checkout", late.Access, nil).Expect(t, 409, "RESALE_HELD")
	a.Call("DELETE", "/tickets/"+ticket+"/resale", seller.Access, nil).Expect(t, 409, "LISTING_BUSY")
	if market := a.Call("GET", "/events/"+e.id+"/resale", "", nil).Expect(t, 200, "").Data["items"].([]any); len(market) != 0 {
		t.Fatalf("a ticket being paid for is still shown: %v", market)
	}

	var codeBefore string
	var versionBefore int
	a.Pool.QueryRow(context.Background(), "SELECT code, barcode_version FROM tickets WHERE id = $1", ticket).Scan(&codeBefore, &versionBefore)
	done := payFor(t, a, buyer, started)
	if done["status"] != "paid" || len(done["ticketIds"].([]any)) != 1 || done["ticketIds"].([]any)[0] != ticket {
		t.Fatalf("paid resale: %v", done)
	}
	// The ticket is the buyer's now, with a new code and barcode.
	a.Call("GET", "/tickets/"+ticket, buyer.Access, nil).Expect(t, 200, "")
	// The seller's screens are told it sold, not that it's missing; nobody else is.
	for _, call := range [][2]string{{"GET", ""}, {"GET", "/resale"}, {"DELETE", "/resale"}} {
		sold := a.Call(call[0], "/tickets/"+ticket+call[1], seller.Access, nil).Expect(t, 404, "TICKET_SOLD").Details
		if sold["amountKobo"] != float64(1200000) || sold["buyerName"] != "Buyer" || sold["eventId"] != e.id {
			t.Fatalf("%s %s after the sale: %v", call[0], call[1], sold)
		}
	}
	a.Call("GET", "/tickets/"+ticket, late.Access, nil).Expect(t, 404, "TICKET_NOT_FOUND")
	inbox := a.Call("GET", "/me/notifications", seller.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(inbox) != 1 || inbox[0].(map[string]any)["kind"] != "resale_sold" || inbox[0].(map[string]any)["data"].(map[string]any)["ticketId"] != ticket {
		t.Fatalf("what the seller was told: %v", inbox)
	}
	var codeAfter string
	var versionAfter int
	a.Pool.QueryRow(context.Background(), "SELECT code, barcode_version FROM tickets WHERE id = $1", ticket).Scan(&codeAfter, &versionAfter)
	if codeAfter == codeBefore || versionAfter != versionBefore+1 {
		t.Fatalf("code %s→%s, version %d→%d", codeBefore, codeAfter, versionBefore, versionAfter)
	}
	// The seller's ₦12,000 waits in their wallet; the organizer gets nothing more.
	if pending := pendingOf(t, a, seller); pending != 1200000 {
		t.Fatalf("seller pending %v", pending)
	}
	if pending := pendingOf(t, a, host); pending != hostBefore {
		t.Fatalf("organizer pending went from %v to %v on a resale", hostBefore, pending)
	}
	a.Call("POST", "/resale/"+listingID+"/checkout", late.Access, nil).Expect(t, 404, "NOT_FOUND")

	// The new holder can resell too, still capped on the original price.
	if again := a.Call("GET", "/tickets/"+ticket+"/resale", buyer.Access, nil).Expect(t, 200, "").Data; again["maxPriceKobo"] != float64(1250000) {
		t.Fatalf("cap after a resale: %v", again)
	}
}

func TestResaleOffers(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	seller := a.SignUp("Seller")
	bidder := a.SignUp("Bidder")
	other := a.SignUp("Other")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 50}}, nil)
	_, tickets := buyPaid(t, a, seller, e, 0, 1)
	ticket := tickets[0]
	listingID := a.Call("PUT", "/tickets/"+ticket+"/resale", seller.Access, map[string]any{"priceKobo": 1200000}).Expect(t, 200, "").Data["listing"].(map[string]any)["id"].(string)

	// Offers go up to the organizer's cap (₦12,500 here), past the asking
	// price if they like, and aren't for your own ticket.
	a.Call("POST", "/resale/"+listingID+"/bids", bidder.Access, map[string]any{"amountKobo": 1250100}).Expect(t, 409, "BID_TOO_HIGH")
	if market := a.Call("GET", "/events/"+e.id+"/resale", bidder.Access, nil).Expect(t, 200, "").Data["items"].([]any); market[0].(map[string]any)["maxPriceKobo"] != float64(1250000) || market[0].(map[string]any)["myBid"] != nil {
		t.Fatalf("the most to offer: %v", market)
	}
	a.Call("POST", "/resale/"+listingID+"/bids", seller.Access, map[string]any{"amountKobo": 1000000}).Expect(t, 409, "BID_NOT_ALLOWED")
	first := a.Call("POST", "/resale/"+listingID+"/bids", bidder.Access, map[string]any{"amountKobo": 1000000}).Expect(t, 201, "").Data["bidId"]
	// A second offer replaces the first.
	if second := a.Call("POST", "/resale/"+listingID+"/bids", bidder.Access, map[string]any{"amountKobo": 1100000}).Expect(t, 201, "").Data["bidId"]; second != first {
		t.Fatalf("a second bid was made instead of raising: %v %v", first, second)
	}
	lowball := a.Call("POST", "/resale/"+listingID+"/bids", other.Access, map[string]any{"amountKobo": 900000}).Expect(t, 201, "").Data["bidId"].(string)
	bids := a.Call("GET", "/tickets/"+ticket+"/resale", seller.Access, nil).Expect(t, 200, "").Data["listing"].(map[string]any)["bids"].([]any)
	if len(bids) != 2 || bids[0].(map[string]any)["amountKobo"] != float64(1100000) {
		t.Fatalf("bids, highest first: %v", bids)
	}
	if who, _ := bids[0].(map[string]any)["bidder"].(map[string]any); who["fullName"] != "Bidder" || who["id"] == "" {
		t.Fatalf("who made the offer: %v", bids[0])
	}
	// The seller hears about each offer and a new amount, not a repeat of one.
	a.Call("POST", "/resale/"+listingID+"/bids", other.Access, map[string]any{"amountKobo": 900000}).Expect(t, 201, "")
	inbox := a.Call("GET", "/me/notifications", seller.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(inbox) != 3 {
		t.Fatalf("offers the seller was told about: %v", inbox)
	}
	if latest := inbox[0].(map[string]any); latest["kind"] != "resale_bid" || latest["body"] != "Other offered ₦9,000 for your ticket." ||
		latest["data"].(map[string]any)["ticketId"] != ticket {
		t.Fatalf("what the seller was told: %v", latest)
	}

	a.Call("POST", "/resale/"+listingID+"/bids/"+lowball+"/reject", seller.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/resale/"+listingID+"/bids/"+first.(string)+"/accept", other.Access, nil).Expect(t, 409, "BID_NOT_ACCEPTABLE")
	accepted := a.Call("POST", "/resale/"+listingID+"/bids/"+first.(string)+"/accept", seller.Access, nil).Expect(t, 200, "")
	if until, _ := time.Parse(time.RFC3339, accepted.Data["reservedUntil"].(string)); until.Before(time.Now().Add(11 * time.Hour)) {
		t.Fatalf("reserved until %v; the window is 12 hours", accepted.Data["reservedUntil"])
	}
	if mail := a.Outbox.Last(t, bidder.Email); mail.Subject == "" {
		t.Fatal("the bidder wasn't told")
	}
	// Set aside: nobody else can buy it, and it's off the market.
	a.Call("POST", "/resale/"+listingID+"/checkout", other.Access, nil).Expect(t, 409, "RESALE_RESERVED")
	if market := a.Call("GET", "/events/"+e.id+"/resale", "", nil).Expect(t, 200, "").Data["items"].([]any); len(market) != 0 {
		t.Fatalf("a reserved ticket is still shown: %v", market)
	}
	// Except to the bidder it's set aside for, who pays from the market.
	mine := a.Call("GET", "/events/"+e.id+"/resale", bidder.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(mine) != 1 {
		t.Fatalf("the bidder can't see the ticket set aside for them: %v", mine)
	}
	if bid, _ := mine[0].(map[string]any)["myBid"].(map[string]any); bid["status"] != "accepted" || bid["amountKobo"] != float64(1100000) || mine[0].(map[string]any)["reservedUntil"] == nil {
		t.Fatalf("the bidder's accepted offer: %v", mine[0])
	}
	if theirs := a.Call("GET", "/events/"+e.id+"/resale", other.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(theirs) != 0 {
		t.Fatalf("someone whose offer was rejected sees the reserved ticket: %v", theirs)
	}

	// The window runs out: the ticket is back on sale.
	a.Pool.Exec(context.Background(), "UPDATE resale_listings SET reserved_until = now() - interval '1 minute' WHERE id = $1", listingID)
	a.Tickets.ExpireHolds(context.Background())
	if market := a.Call("GET", "/events/"+e.id+"/resale", "", nil).Expect(t, 200, "").Data["items"].([]any); len(market) != 1 {
		t.Fatalf("after the window: %v", market)
	}
	// Offer more than the asking price and pay it: ₦12,500 + 5% + ₦100.
	again := a.Call("POST", "/resale/"+listingID+"/bids", bidder.Access, map[string]any{"amountKobo": 1250000}).Expect(t, 201, "").Data["bidId"].(string)
	a.Call("POST", "/resale/"+listingID+"/bids/"+again+"/accept", seller.Access, nil).Expect(t, 200, "")
	bought := order(a.Call("POST", "/resale/"+listingID+"/checkout", bidder.Access, nil).Expect(t, 201, ""))
	if bought["totalKobo"] != float64(1322500) {
		t.Fatalf("paying an accepted offer: %v", bought)
	}
	payFor(t, a, bidder, bought)
	a.Call("GET", "/tickets/"+ticket, bidder.Access, nil).Expect(t, 200, "")
	if pending := pendingOf(t, a, seller); pending != 1250000 {
		t.Fatalf("seller pending %v", pending)
	}
}

func TestResaleRules(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 50}}, nil)
	_, paid := buyPaid(t, a, fan, e, 0, 2)
	freeEvent := newEvent(t, a, host, []map[string]any{{"name": "Free", "priceKobo": 0, "quantity": 50}}, nil)
	free := order(a.Call("POST", "/events/"+freeEvent.id+"/checkout", fan.Access, map[string]any{"dateId": freeEvent.dateID, "tierId": freeEvent.tiers[0]}).Expect(t, 201, ""))["ticketIds"].([]any)[0].(string)

	// Free tickets are sent, not sold.
	if options := a.Call("GET", "/tickets/"+free+"/resale", fan.Access, nil).Expect(t, 200, "").Data; options["canList"] != false {
		t.Fatalf("free ticket: %v", options)
	}
	a.Call("PUT", "/tickets/"+free+"/resale", fan.Access, map[string]any{"priceKobo": 100000}).Expect(t, 409, "NOT_RESELLABLE")

	// A ticket that gets used comes off sale by itself.
	a.Call("PUT", "/tickets/"+paid[0]+"/resale", fan.Access, map[string]any{"priceKobo": 1000000}).Expect(t, 200, "")
	a.Pool.Exec(context.Background(), "UPDATE tickets SET status = 'used', used_at = now() WHERE id = $1", paid[0])
	var status string
	a.Pool.QueryRow(context.Background(), "SELECT status FROM resale_listings WHERE ticket_id = $1", paid[0]).Scan(&status)
	if status != "cancelled" {
		t.Fatalf("a used ticket's listing is %s", status)
	}

	// The organizer can turn resale off.
	a.Call("PATCH", "/events/"+e.id, host.Access, map[string]any{"resale": map[string]any{"enabled": false}}).Expect(t, 200, "")
	a.Call("PUT", "/tickets/"+paid[1]+"/resale", fan.Access, map[string]any{"priceKobo": 1000000}).Expect(t, 409, "NOT_RESELLABLE")
	a.Call("PATCH", "/events/"+e.id, host.Access, map[string]any{"resale": map[string]any{"maxMarkupPct": 500}}).Expect(t, 400, "VALIDATION_FAILED")
	if page := a.Call("GET", "/events/"+e.id, "", nil).Expect(t, 200, "").Data["event"].(map[string]any)["resale"].(map[string]any); page["enabled"] != false {
		t.Fatalf("resale terms on the page: %v", page)
	}
}

func TestCancellingRefundsResalesToo(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	seller := a.SignUp("Seller")
	buyer := a.SignUp("Buyer")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 50}}, nil)
	_, tickets := buyPaid(t, a, seller, e, 0, 1)
	listingID := a.Call("PUT", "/tickets/"+tickets[0]+"/resale", seller.Access, map[string]any{"priceKobo": 1200000}).Expect(t, 200, "").Data["listing"].(map[string]any)["id"].(string)
	payFor(t, a, buyer, order(a.Call("POST", "/resale/"+listingID+"/checkout", buyer.Access, nil).Expect(t, 201, "")))

	// Both payments go back: the seller's to the seller, the resale to its
	// buyer. Paystack's fees on both are the organizer's.
	result := a.Call("POST", "/events/"+e.id+"/cancel", host.Access, nil).Expect(t, 200, "").Data
	if result["refunds"] != float64(2) {
		t.Fatalf("cancellation: %v", result)
	}
	if sent, err := a.Tickets.SendRefunds(context.Background()); err != nil || sent != 2 {
		t.Fatalf("sent %d refunds (%v)", sent, err)
	}
	if pending := pendingOf(t, a, seller); pending != 0 {
		t.Fatalf("seller still has %v pending", pending)
	}
	// Paystack's fees: ₦10,000 → ₦250; ₦12,700 → ₦290.50.
	if pending := pendingOf(t, a, host); pending != -(25000 + 29050) {
		t.Fatalf("organizer pending %v", pending)
	}
}

// kindsIn lists the kinds in someone's inbox, newest first.
func kindsIn(t *testing.T, a *testapp.App, who testapp.SignedIn) []string {
	t.Helper()
	var kinds []string
	for _, item := range a.Call("GET", "/me/notifications", who.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
		kinds = append(kinds, item.(map[string]any)["kind"].(string))
	}
	return kinds
}

func TestTheWaitlistHearsAboutResales(t *testing.T) {
	a := testapp.New(t)
	ctx := context.Background()
	host := a.SignUp("Host")
	seller := a.SignUp("Seller")
	waiter := a.SignUp("Waiter")
	blocker := a.SignUp("Blocker")
	e := newEvent(t, a, host, []map[string]any{{"name": "Only", "priceKobo": 1000000, "quantity": 1}}, nil)
	_, tickets := buyPaid(t, a, seller, e, 0, 1)
	for _, who := range []testapp.SignedIn{waiter, blocker, seller} {
		a.Call("POST", "/events/"+e.id+"/dates/"+e.dateID+"/waitlist", who.Access, nil).Expect(t, 200, "")
	}
	a.Call("POST", "/people/"+seller.UserID+"/block", blocker.Access, nil).Expect(t, 200, "")

	// Nothing for sale, nothing to say.
	if told, err := a.Tickets.NotifyWaitlistResales(ctx); err != nil || told != 0 {
		t.Fatalf("told %d before any listing (%v)", told, err)
	}

	a.Call("PUT", "/tickets/"+tickets[0]+"/resale", seller.Access, map[string]any{"priceKobo": 1100000}).Expect(t, 200, "")
	// Only the waiter hears: not the seller about their own ticket, nor someone who blocked them.
	if told, err := a.Tickets.NotifyWaitlistResales(ctx); err != nil || told != 1 {
		t.Fatalf("told %d (%v)", told, err)
	}
	if kinds := kindsIn(t, a, waiter); len(kinds) == 0 || kinds[0] != "waitlist_resale" {
		t.Fatalf("waiter's inbox: %v", kinds)
	}
	for _, who := range []testapp.SignedIn{seller, blocker} {
		for _, kind := range kindsIn(t, a, who) {
			if kind == "waitlist_resale" {
				t.Fatal("the seller or the blocker was told")
			}
		}
	}

	// Once is enough for one listing; a reprice isn't a new one.
	a.Call("PUT", "/tickets/"+tickets[0]+"/resale", seller.Access, map[string]any{"priceKobo": 1050000}).Expect(t, 200, "")
	if told, _ := a.Tickets.NotifyWaitlistResales(ctx); told != 0 {
		t.Fatalf("told %d again", told)
	}
}
