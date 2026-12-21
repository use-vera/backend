//go:build integration

package tickets_test

import (
	"bytes"
	"context"
	"image/png"
	"strings"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

func TestEntryCodesAreEmailedAnHourBefore(t *testing.T) {
	a := testapp.New(t)
	ctx := context.Background()
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	friend := a.SignUp("Friend")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 500000, "quantity": 50}}, nil)
	_, tickets := buyPaid(t, a, fan, e, 0, 2)
	a.Outbox.Forget(fan.Email)
	send := func() {
		t.Helper()
		if _, err := a.Tickets.SendTicketCodes(ctx); err != nil {
			t.Fatal(err)
		}
	}
	startsIn := func(interval string) {
		t.Helper()
		if _, err := a.Pool.Exec(ctx, "UPDATE event_occurrences SET starts_at = now() + $2::interval, ends_at = now() + $2::interval + interval '4 hours' WHERE id = $1", e.dateID, interval); err != nil {
			t.Fatal(err)
		}
	}

	startsIn("70 minutes")
	send()
	if a.Outbox.Has(fan.Email) {
		t.Fatal("the codes went out more than an hour early")
	}

	startsIn("55 minutes")
	send()
	email := a.Outbox.Last(t, fan.Email)
	if !strings.HasPrefix(email.Subject, "Your tickets for ") || len(email.Inline) != 2 {
		t.Fatalf("one email with both codes: %q with %d", email.Subject, len(email.Inline))
	}
	for i, image := range email.Inline {
		if _, err := png.Decode(bytes.NewReader(image.PNG)); err != nil {
			t.Fatalf("code %d isn't a picture: %v", i, err)
		}
		if !strings.Contains(email.HTML, `src="cid:`+image.ID+`"`) {
			t.Fatalf("the email doesn't show %s", image.ID)
		}
	}
	for _, id := range tickets {
		held := a.Call("GET", "/tickets/"+id, fan.Access, nil).Expect(t, 200, "").Data
		code := held["tickets"].([]any)[0].(map[string]any)["code"].(string)
		if !strings.Contains(email.Text, code) || !strings.Contains(email.HTML, code) {
			t.Fatalf("the email is missing %s", code)
		}
	}

	// Once.
	a.Outbox.Forget(fan.Email)
	send()
	if a.Outbox.Has(fan.Email) {
		t.Fatal("the codes went out twice")
	}

	// A ticket that changes hands gets a new code, so its new holder gets the email.
	handle := a.SetHandle(friend)
	transfer := a.Call("POST", "/tickets/"+tickets[0]+"/send", fan.Access, map[string]any{"handle": handle}).Expect(t, 201, "").Data["transferId"].(string)
	a.Call("POST", "/transfers/"+transfer+"/accept", friend.Access, nil).Expect(t, 200, "")
	a.Outbox.Forget(friend.Email)
	a.Outbox.Forget(fan.Email)
	send()
	if theirs := a.Outbox.Last(t, friend.Email); len(theirs.Inline) != 1 || !strings.HasPrefix(theirs.Subject, "Your ticket for ") {
		t.Fatalf("the new holder's email: %q with %d codes", theirs.Subject, len(theirs.Inline))
	}
	if a.Outbox.Has(fan.Email) {
		t.Fatal("the sender was emailed again")
	}
}

func TestAnAcceptedOfferCanBeFoundAndPaidFor(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	seller := a.SignUp("Seller")
	buyer := a.SignUp("Buyer")
	other := a.SignUp("Other")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 50}}, nil)
	_, tickets := buyPaid(t, a, seller, e, 0, 1)
	listing := a.Call("PUT", "/tickets/"+tickets[0]+"/resale", seller.Access, map[string]any{"priceKobo": 1200000}).Expect(t, 200, "").Data["listing"].(map[string]any)["id"].(string)
	offers := func(who testapp.SignedIn) []any {
		return a.Call("GET", "/me/resale-offers", who.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	}
	bid := a.Call("POST", "/resale/"+listing+"/bids", buyer.Access, map[string]any{"amountKobo": 1100000}).Expect(t, 201, "").Data["bidId"].(string)
	if len(offers(buyer)) != 0 {
		t.Fatal("an offer the seller hasn't taken isn't ready to pay")
	}
	a.Call("POST", "/resale/"+listing+"/bids/"+bid+"/accept", seller.Access, nil).Expect(t, 200, "")

	mine := offers(buyer)
	if len(mine) != 1 || len(offers(other)) != 0 || len(offers(seller)) != 0 {
		t.Fatalf("accepted offers: %v", mine)
	}
	offer := mine[0].(map[string]any)
	// ₦11,000 + 5% + ₦100, not the ₦12,000 asked.
	if offer["listingId"] != listing || offer["eventId"] != e.id || offer["buyerPaysKobo"] != float64(1165000) || offer["paying"] != false {
		t.Fatalf("the offer: %v", offer)
	}
	market := a.Call("GET", "/events/"+e.id+"/resale", buyer.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if myBid := market[0].(map[string]any)["myBid"].(map[string]any); myBid["buyerPaysKobo"] != float64(1165000) {
		t.Fatalf("the market's price for the offer: %v", myBid)
	}

	// Started but unpaid: still theirs to find. Backing out makes it payable again.
	o := order(a.Call("POST", "/resale/"+listing+"/checkout", buyer.Access, nil).Expect(t, 201, ""))
	if now := offers(buyer); len(now) != 1 || now[0].(map[string]any)["paying"] != true {
		t.Fatalf("while paying: %v", now)
	}
	a.Call("POST", "/orders/"+o["id"].(string)+"/cancel", buyer.Access, nil).Expect(t, 200, "")
	if now := offers(buyer); len(now) != 1 || now[0].(map[string]any)["paying"] != false {
		t.Fatalf("after backing out: %v", now)
	}

	o = order(a.Call("POST", "/resale/"+listing+"/checkout", buyer.Access, nil).Expect(t, 201, ""))
	if o["totalKobo"] != offer["buyerPaysKobo"] {
		t.Fatalf("charged %v, shown %v", o["totalKobo"], offer["buyerPaysKobo"])
	}
	payFor(t, a, buyer, o)
	if len(offers(buyer)) != 0 {
		t.Fatal("a paid offer is still waiting to be paid")
	}
}
