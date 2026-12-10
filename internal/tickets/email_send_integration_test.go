//go:build integration

package tickets_test

import (
	"strings"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

// A ticket sent to an email address with no account waits on the address;
// signing up with it is what lets someone take it.
func TestSendingATicketToAnEmail(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	friend := a.SignUp("Friend")
	e := newEvent(t, a, host, []map[string]any{{"name": "Entry", "priceKobo": 0, "quantity": 20}}, nil)
	ticket := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 3}).Expect(t, 201, ""))
	ids := ticket["ticketIds"].([]any)
	first, second, third := ids[0].(string), ids[1].(string), ids[2].(string)

	a.Call("POST", "/tickets/"+first+"/send", fan.Access, map[string]any{"email": "not an email"}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("POST", "/tickets/"+first+"/send", fan.Access, map[string]any{"email": fan.Email}).Expect(t, 404, "USER_NOT_FOUND")

	// An address with an account is that account.
	a.Call("POST", "/tickets/"+first+"/send", fan.Access, map[string]any{"email": strings.ToUpper(friend.Email)}).Expect(t, 201, "")
	if items := a.Call("GET", "/me/transfers", friend.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(items) != 1 {
		t.Fatalf("the friend should see it: %v", items)
	}

	// A new address gets an email, and the offer waits on it.
	newcomer := testapp.NewEmail()
	sent := a.Call("POST", "/tickets/"+second+"/send", fan.Access, map[string]any{"email": newcomer}).Expect(t, 201, "")
	if msg := a.Outbox.Last(t, newcomer); !strings.Contains(msg.Subject, "Fan sent you a ticket") {
		t.Fatalf("invite: %q", msg.Subject)
	}
	mine := a.Call("GET", "/me/transfers", fan.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	var outgoing map[string]any
	for _, item := range mine {
		if item.(map[string]any)["id"] == sent.Data["transferId"] {
			outgoing = item.(map[string]any)
		}
	}
	if outgoing == nil || outgoing["toEmail"] != newcomer || outgoing["incoming"] != false {
		t.Fatalf("the sender's view: %v", mine)
	}
	// Someone else can't take it.
	a.Call("POST", "/transfers/"+sent.Data["transferId"].(string)+"/accept", friend.Access, nil).Expect(t, 404, "TRANSFER_NOT_FOUND")

	// They sign up with that address, see it, and take it.
	arrived := a.SignUpAs("Newcomer", newcomer)
	incoming := a.Call("GET", "/me/transfers", arrived.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(incoming) != 1 || incoming[0].(map[string]any)["incoming"] != true {
		t.Fatalf("the newcomer's view: %v", incoming)
	}
	taken := a.Call("POST", "/transfers/"+sent.Data["transferId"].(string)+"/accept", arrived.Access, nil).Expect(t, 200, "")
	if taken.Data["tickets"].([]any)[0].(map[string]any)["id"] != second {
		t.Fatalf("accepted: %v", taken.Data)
	}

	// Declining an emailed offer, once signed up, works the same way.
	other := testapp.NewEmail()
	again := a.Call("POST", "/tickets/"+third+"/send", fan.Access, map[string]any{"email": other}).Expect(t, 201, "")
	declined := a.SignUpAs("Other", other)
	a.Call("POST", "/transfers/"+again.Data["transferId"].(string)+"/decline", declined.Access, nil).Expect(t, 200, "")
}

// Extras are handed over by the organizer or door staff, never more than
// were bought, and the wallet shows what's left to collect.
func TestHandingOverExtras(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	door := a.SignUp("Door")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Entry", "priceKobo": 0, "quantity": 20}}, nil)
	a.Call("POST", "/events/"+e.id+"/staff", host.Access, map[string]any{"userId": door.UserID}).Expect(t, 200, "")
	set := a.Call("PUT", "/events/"+e.id+"/add-ons", host.Access, map[string]any{"addOns": []map[string]any{
		{"name": "Drink", "priceKobo": 100000, "redemption": "desk", "maxPerTicket": 3, "variants": []map[string]any{{"name": "", "stock": 10}}},
	}}).Expect(t, 200, "")
	drink := variantID(addOnsOf(t, set)[0], 0)
	o := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{
		"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 1, "addOns": []map[string]any{{"variantId": drink, "quantity": 3}},
	}).Expect(t, 201, ""))
	path := "/events/" + e.id + "/add-ons/redeem"
	body := func(quantity int) map[string]any {
		return map[string]any{"orderId": o["id"], "variantId": drink, "quantity": quantity}
	}

	// Not paid yet: nothing to hand over.
	a.Call("POST", path, door.Access, body(1)).Expect(t, 409, "ORDER_NOT_PAID")
	payFor(t, a, fan, o)

	a.Call("POST", path, fan.Access, body(1)).Expect(t, 403, "FORBIDDEN")

	// The desk looks the ticket up by its code without checking it in.
	code := a.Call("GET", "/me/tickets", fan.Access, nil).Expect(t, 200, "").Data["dates"].([]any)[0].(map[string]any)["tickets"].([]any)[0].(map[string]any)["code"].(string)
	lookup := "/events/" + e.id + "/tickets/lookup?code="
	a.Call("GET", lookup+code, fan.Access, nil).Expect(t, 403, "FORBIDDEN")
	a.Call("GET", lookup+"NOPE", door.Access, nil).Expect(t, 404, "TICKET_NOT_FOUND")
	found := a.Call("GET", lookup+strings.ToLower(code), door.Access, nil).Expect(t, 200, "").Data["ticket"].(map[string]any)
	extras := found["addOns"].([]any)
	if found["status"] != "valid" || found["name"] != "Fan" || len(extras) != 1 || extras[0].(map[string]any)["variantId"] != drink {
		t.Fatalf("the desk's lookup: %v", found)
	}

	if got := a.Call("POST", path, door.Access, body(2)).Expect(t, 200, "").Data["addOn"].(map[string]any); got["redeemed"] != float64(2) {
		t.Fatalf("after two: %v", got)
	}
	// Asking for more than is left hands over what's left.
	if got := a.Call("POST", path, host.Access, body(5)).Expect(t, 200, "").Data["addOn"].(map[string]any); got["redeemed"] != float64(3) {
		t.Fatalf("after the rest: %v", got)
	}
	a.Call("POST", path, door.Access, body(1)).Expect(t, 409, "ALREADY_COLLECTED")

	// The desk's summary: three bought, three handed over.
	fulfilment := "/events/" + e.id + "/add-ons/fulfilment"
	a.Call("GET", fulfilment, fan.Access, nil).Expect(t, 403, "FORBIDDEN")
	items := a.Call("GET", fulfilment, door.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["sold"] != float64(3) || items[0].(map[string]any)["collected"] != float64(3) || items[0].(map[string]any)["outstanding"] != float64(0) {
		t.Fatalf("the desk's summary: %v", items)
	}

	wallet := a.Call("GET", "/me/tickets", fan.Access, nil).Expect(t, 200, "")
	extra := wallet.Data["dates"].([]any)[0].(map[string]any)["tickets"].([]any)[0].(map[string]any)["addOns"].([]any)[0].(map[string]any)
	if extra["redeemed"] != float64(3) {
		t.Fatalf("the wallet: %v", extra)
	}
}
