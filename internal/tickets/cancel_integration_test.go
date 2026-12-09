//go:build integration

package tickets_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

func TestCancellingAnEventRefundsEveryone(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	waiting := a.SignUp("Still Paying")
	mallory := a.SignUp("Mallory")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 500000, "quantity": 20}}, nil)

	paid := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 2}).Expect(t, 201, ""))
	reference := paid["payment"].(map[string]any)["reference"].(string)
	a.Paystack.Pay(reference)
	a.Call("POST", "/orders/"+paid["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, "")
	pending := order(a.Call("POST", "/events/"+e.id+"/checkout", waiting.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 201, ""))

	a.Call("POST", "/events/"+e.id+"/cancel", mallory.Access, map[string]any{"reason": "x"}).Expect(t, 403, "FORBIDDEN")
	result := a.Call("POST", "/events/"+e.id+"/cancel", host.Access, map[string]any{"reason": "The venue flooded."}).Expect(t, 200, "")
	if result.Data["tickets"] != float64(2) || result.Data["refunds"] != float64(1) || result.Data["refundKobo"] != float64(1000000) {
		t.Fatalf("cancellation: %v", result.Data)
	}
	a.Call("POST", "/events/"+e.id+"/cancel", host.Access, nil).Expect(t, 409, "EVENT_CANCELLED")

	// Tickets stop working at once; the checkout in progress is let go.
	if dates := a.Call("GET", "/me/tickets", fan.Access, nil).Expect(t, 200, "").Data["dates"].([]any); len(dates) != 0 {
		t.Fatalf("cancelled tickets still in the wallet: %v", dates)
	}
	if order(a.Call("GET", "/orders/"+pending["id"].(string), waiting.Access, nil).Expect(t, 200, ""))["status"] != "cancelled" {
		t.Fatal("the unpaid checkout should be cancelled")
	}

	// The worker sends the refund; Paystack down first, then up.
	a.Paystack.FailRefunds = true
	if sent, _ := a.Tickets.SendRefunds(context.Background()); sent != 0 {
		t.Fatal("a refund was counted as sent while Paystack refused it")
	}
	a.Paystack.FailRefunds = false
	a.Pool.Exec(context.Background(), "UPDATE refunds SET next_attempt_at = now() WHERE order_id = $1", paid["id"])
	if sent, err := a.Tickets.SendRefunds(context.Background()); err != nil || sent != 1 {
		t.Fatalf("sent %d refunds (%v)", sent, err)
	}
	if a.Paystack.RefundedFor(reference) != 1000000 {
		t.Fatalf("refunded %d kobo", a.Paystack.RefundedFor(reference))
	}
	if order(a.Call("GET", "/orders/"+paid["id"].(string), fan.Access, nil).Expect(t, 200, ""))["status"] != "refunded" {
		t.Fatal("the order should be refunded")
	}
	// Running again sends nothing twice.
	a.Tickets.SendRefunds(context.Background())
	if a.Paystack.RefundedFor(reference) != 1000000 {
		t.Fatal("a refund went twice")
	}

	// Ticket holders are told, after the short wait that groups messages.
	a.Pool.Exec(context.Background(), "UPDATE event_updates SET created_at = now() - interval '5 minutes' WHERE event_id = $1", e.id)
	if _, err := a.Tickets.SendEventUpdates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if message := a.Outbox.Last(t, fan.Email); !strings.Contains(message.Subject, "Cancelled") || !strings.Contains(message.Text, "venue flooded") {
		t.Fatalf("cancellation email: %q %q", message.Subject, message.Text)
	}
}

func TestEditsAndAnnouncementsReachTicketHolders(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Entry", "priceKobo": 0, "quantity": 20}}, nil)
	a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 201, "")

	// Two edits close together become one email.
	later := time.Now().Add(11 * 24 * time.Hour)
	a.Call("PATCH", "/events/"+e.id, host.Access, map[string]any{"startsAt": iso(later), "endsAt": iso(later.Add(3 * time.Hour))}).Expect(t, 200, "")
	a.Call("PATCH", "/events/"+e.id, host.Access, map[string]any{"address": "2 New Street, Lagos"}).Expect(t, 200, "")
	a.Call("POST", "/events/"+e.id+"/announcements", host.Access, map[string]any{"message": "Doors open at 7. Bring ID."}).Expect(t, 201, "")
	a.Call("POST", "/events/"+e.id+"/announcements", fan.Access, map[string]any{"message": "spam"}).Expect(t, 403, "FORBIDDEN")

	// Nothing goes before the grouping window has passed.
	if sent, _ := a.Tickets.SendEventUpdates(context.Background()); sent != 0 {
		t.Fatalf("sent %d too early", sent)
	}
	a.Pool.Exec(context.Background(), "UPDATE event_updates SET created_at = now() - interval '5 minutes' WHERE event_id = $1", e.id)
	if sent, err := a.Tickets.SendEventUpdates(context.Background()); err != nil || sent != 1 {
		t.Fatalf("sent %d emails (%v); want 1 combined", sent, err)
	}
	message := a.Outbox.Last(t, fan.Email)
	for _, want := range []string{"the time", "where it is", "Doors open at 7"} {
		if !strings.Contains(message.Text, want) {
			t.Fatalf("the update email should mention %q: %q", want, message.Text)
		}
	}
	// And it isn't sent again.
	a.Outbox.Forget(fan.Email)
	a.Tickets.SendEventUpdates(context.Background())
	if a.Outbox.Has(fan.Email) {
		t.Fatal("an update went twice")
	}
}
