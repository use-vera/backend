//go:build integration

package tickets_test

import (
	"context"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

func TestAnEndedDateCantBeCalledOff(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 10}}, nil)
	paid, _ := buyPaid(t, a, fan, e, 0, 1)

	// Over, and its money may already be settled and withdrawn.
	if _, err := a.Pool.Exec(context.Background(),
		"UPDATE event_occurrences SET starts_at = now() - interval '5 hours', ends_at = now() - interval '1 hour' WHERE id = $1", e.dateID); err != nil {
		t.Fatal(err)
	}
	a.Call("POST", "/events/"+e.id+"/dates/"+e.dateID+"/cancel", host.Access, map[string]any{"reason": "Changed my mind"}).Expect(t, 404, "DATE_NOT_FOUND")
	if _, err := a.Tickets.SendRefunds(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := a.Paystack.RefundedFor(paid["payment"].(map[string]any)["reference"].(string)); got != 0 {
		t.Fatalf("refunded %d for a date that was over", got)
	}
}

func TestOneBuyerCantHoldTheRoom(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 100}}, nil)
	for range 3 {
		a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 10}).Expect(t, 201, "")
	}
	a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 10}).Expect(t, 409, "TOO_MANY_CHECKOUTS")
}

func TestARevivedOrderMustWinItsPromoAgain(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 50}}, nil)
	a.Call("POST", "/events/"+e.id+"/promo-codes", host.Access, map[string]any{
		"name": "Once", "code": "ONCE10", "discountType": "percent", "discountValue": 10, "maxUses": 1,
	}).Expect(t, 201, "")
	checkout := func() map[string]any {
		return order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{
			"dateId": e.dateID, "tierId": e.tiers[0], "promoCode": "ONCE10",
		}).Expect(t, 201, ""))
	}

	// Start, cancel (the use comes back), start again and pay.
	first := checkout()
	a.Call("POST", "/orders/"+first["id"].(string)+"/cancel", fan.Access, nil).Expect(t, 200, "")
	second := checkout()
	if payFor(t, a, fan, second)["status"] != "paid" {
		t.Fatal("the second order should be paid")
	}
	// Paying the cancelled one's link afterwards doesn't get the code twice.
	if late := payFor(t, a, fan, first); late["status"] == "paid" {
		t.Fatalf("a revived order reused a spent code: %v", late)
	}
}
