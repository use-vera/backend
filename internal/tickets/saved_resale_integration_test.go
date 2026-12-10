//go:build integration

package tickets_test

import (
	"context"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

func TestSavingASoldOutEventWatchesItsResales(t *testing.T) {
	a := testapp.New(t)
	ctx := context.Background()
	host := a.SignUp("Host")
	seller := a.SignUp("Seller")
	saver := a.SignUp("Saver")
	early := a.SignUp("Early")
	e := newEvent(t, a, host, []map[string]any{{"name": "Only", "priceKobo": 1000000, "quantity": 2}}, nil)
	for _, who := range []testapp.SignedIn{saver, early} {
		a.Call("POST", "/events/"+e.id+"/save", who.Access, nil).Expect(t, 200, "")
	}

	// A listing while seats are still on sale says nothing: just buy one.
	_, first := buyPaid(t, a, seller, e, 0, 1)
	a.Call("PUT", "/tickets/"+first[0]+"/resale", seller.Access, map[string]any{"priceKobo": 1100000}).Expect(t, 200, "")
	if told, err := a.Tickets.NotifySavedResales(ctx); err != nil || told != 0 {
		t.Fatalf("told %d while seats were on sale (%v)", told, err)
	}

	// Sold out (the early saver took the last seat), a new listing is news,
	// but not to someone who now holds a ticket for the date.
	buyPaid(t, a, early, e, 0, 1)
	a.Call("DELETE", "/tickets/"+first[0]+"/resale", seller.Access, nil).Expect(t, 200, "")
	a.Call("PUT", "/tickets/"+first[0]+"/resale", seller.Access, map[string]any{"priceKobo": 1050000}).Expect(t, 200, "")
	if told, err := a.Tickets.NotifySavedResales(ctx); err != nil || told != 1 {
		t.Fatalf("told %d once sold out (%v)", told, err)
	}
	if kinds := kindsIn(t, a, saver); len(kinds) == 0 || kinds[0] != "saved_resale" {
		t.Fatalf("the saver's inbox: %v", kinds)
	}
	for _, kind := range kindsIn(t, a, early) {
		if kind == "saved_resale" {
			t.Fatal("someone with a ticket was told")
		}
	}

	// Told once: the same listing isn't news again.
	if told, _ := a.Tickets.NotifySavedResales(ctx); told != 0 {
		t.Fatalf("told %d again", told)
	}
}
