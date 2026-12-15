//go:build integration

package tickets_test

import (
	"context"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

// The wallet carries what the ticket screens show beside the barcode, in
// the same single read.
func TestWalletTicketExtras(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	friend := a.SignUp("Friend")
	e := newEvent(t, a, host, []map[string]any{
		{"name": "Regular", "priceKobo": 1000000, "quantity": 50},
		{"name": "VIP", "priceKobo": 3000000, "quantity": 5},
	}, nil)
	set := a.Call("PUT", "/events/"+e.id+"/add-ons", host.Access, map[string]any{"addOns": []map[string]any{
		{"name": "Parking", "priceKobo": 200000, "redemption": "desk", "location": "Gate B", "variants": []map[string]any{{"name": "", "stock": 5}}},
	}}).Expect(t, 200, "")
	parking := variantID(addOnsOf(t, set)[0], 0)

	o := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{
		"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 2, "addOns": []map[string]any{{"variantId": parking, "quantity": 1}},
	}).Expect(t, 201, ""))
	paid := payFor(t, a, fan, o)
	ids := paid["ticketIds"].([]any)
	first, second := ids[0].(string), ids[1].(string)

	a.Call("PUT", "/tickets/"+first+"/resale", fan.Access, map[string]any{"priceKobo": 1100000}).Expect(t, 200, "")
	a.Call("POST", "/tickets/"+second+"/send", fan.Access, map[string]any{"userId": friend.UserID}).Expect(t, 201, "")

	wallet := a.Call("GET", "/me/tickets", fan.Access, nil).Expect(t, 200, "")
	if wallet.Queries != 1 {
		t.Fatalf("the wallet took %d queries", wallet.Queries)
	}
	byID := map[string]map[string]any{}
	for _, k := range wallet.Data["dates"].([]any)[0].(map[string]any)["tickets"].([]any) {
		tk := k.(map[string]any)
		byID[tk["id"].(string)] = tk
	}
	one, two := byID[first], byID[second]
	if resale := one["resale"].(map[string]any); resale["priceKobo"] != float64(1100000) || resale["openBids"] != float64(0) {
		t.Fatalf("listed ticket: %v", one)
	}
	if extras := one["addOns"].([]any); len(extras) != 1 || extras[0].(map[string]any)["location"] != "Gate B" {
		t.Fatalf("the order's extras ride on its first ticket: %v", one["addOns"])
	}
	if len(two["addOns"].([]any)) != 0 || two["resale"] != nil {
		t.Fatalf("second ticket: %v", two)
	}
	if send := two["pendingTransfer"].(map[string]any); send["toName"] != "Friend" {
		t.Fatalf("pending send: %v", two)
	}
	if one["canUpgrade"] != true {
		t.Fatal("VIP is on sale and pricier, so the ticket can move up")
	}

	// One ticket on its own reads the same.
	single := a.Call("GET", "/tickets/"+first, fan.Access, nil).Expect(t, 200, "")
	if tk := single.Data["tickets"].([]any)[0].(map[string]any); tk["resale"] == nil || tk["canUpgrade"] != true {
		t.Fatalf("one ticket: %v", tk)
	}

	// Once the date is over, there's nothing left to upgrade to.
	if _, err := a.Pool.Exec(context.Background(),
		"UPDATE event_occurrences SET starts_at = now() - interval '6 hours', ends_at = now() - interval '1 hour' WHERE id = $1", e.dateID); err != nil {
		t.Fatal(err)
	}
	over := a.Call("GET", "/tickets/"+first, fan.Access, nil).Expect(t, 200, "")
	if tk := over.Data["tickets"].([]any)[0].(map[string]any); tk["canUpgrade"] != false {
		t.Fatalf("a ticket for a date that's over: %v", tk)
	}
}
