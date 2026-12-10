//go:build integration

package tickets_test

import (
	"context"
	"strings"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

func TestRefundingAPurchase(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	other := a.SignUp("Other")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 1000000, "quantity": 10}}, nil)
	paid, tickets := buyPaid(t, a, fan, e, 0, 2)
	path := "/tickets/" + tickets[1] + "/refund"

	// Only the organizer: to anyone else the ticket doesn't exist.
	a.Call("GET", path, fan.Access, nil).Expect(t, 404, "TICKET_NOT_FOUND")
	a.Call("POST", path, other.Access, nil).Expect(t, 404, "TICKET_NOT_FOUND")

	// The confirm step: one ticket names the whole purchase.
	preview := a.Call("GET", path, host.Access, nil).Expect(t, 200, "").Data["refund"].(map[string]any)
	if preview["tickets"] != float64(2) || preview["refundKobo"] != paid["totalKobo"] || preview["orderId"] != paid["id"] {
		t.Fatalf("preview: %v (paid %v)", preview, paid["totalKobo"])
	}

	done := a.Call("POST", path, host.Access, nil).Expect(t, 200, "").Data["refund"].(map[string]any)
	if done["tickets"] != float64(2) || done["refundKobo"] != paid["totalKobo"] {
		t.Fatalf("refund: %v", done)
	}
	if mail := a.Outbox.Last(t, fan.Email); !strings.Contains(mail.Subject, "Refunded") {
		t.Fatalf("the buyer wasn't told: %q", mail.Subject)
	}
	// Both tickets stop working, the seats go back on sale, and the money is queued.
	for _, id := range tickets {
		ticket := a.Call("GET", "/tickets/"+id, fan.Access, nil).Expect(t, 200, "").Data["tickets"].([]any)[0].(map[string]any)
		if ticket["state"] != "refunded" {
			t.Fatalf("a refunded ticket reads %v", ticket["state"])
		}
	}
	if dates := a.Call("GET", "/me/tickets", fan.Access, nil).Expect(t, 200, "").Data["dates"].([]any); len(dates) != 0 {
		t.Fatalf("refunded tickets still in the wallet: %v", dates)
	}
	var queued int64
	if err := a.Pool.QueryRow(context.Background(), "SELECT amount_kobo FROM refunds WHERE order_id = $1", paid["id"]).Scan(&queued); err != nil || float64(queued) != paid["totalKobo"] {
		t.Fatalf("refund queued: %v %v", queued, err)
	}
	var sold int
	if err := a.Pool.QueryRow(context.Background(), "SELECT sold FROM tier_sales WHERE occurrence_id = $1", e.dateID).Scan(&sold); err != nil || sold != 0 {
		t.Fatalf("seats back on sale: sold %v %v", sold, err)
	}
	a.Call("POST", path, host.Access, nil).Expect(t, 409, "ALREADY_REFUNDED")

	// A purchase with a ticket on resale can't be: someone else may pay for it.
	_, listed := buyPaid(t, a, fan, e, 0, 1)
	a.Call("PUT", "/tickets/"+listed[0]+"/resale", fan.Access, map[string]any{"priceKobo": 1100000}).Expect(t, 200, "")
	a.Call("POST", "/tickets/"+listed[0]+"/refund", host.Access, nil).Expect(t, 409, "RESALE_ACTIVE")
}
