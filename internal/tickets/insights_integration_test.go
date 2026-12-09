//go:build integration

package tickets_test

import (
	"context"
	"strings"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

func TestSalesInsightsAndExports(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("=HYPERLINK(\"x\")") // a name that tries to be a spreadsheet formula
	other := a.SignUp("Other")
	staff := a.SignUp("Door Staff")
	e := newEvent(t, a, host, []map[string]any{
		{"name": "Regular", "priceKobo": 500000, "quantity": 50},
		{"name": "VIP", "priceKobo": 2000000, "quantity": 10},
	}, nil)
	buyPaid(t, a, fan, e, 0, 2)
	_, vip := buyPaid(t, a, other, e, 1, 1)
	a.Pool.Exec(context.Background(), "UPDATE tickets SET status = 'used', used_at = now() WHERE id = $1", vip[0])
	a.Call("POST", "/events/"+e.id+"/staff", host.Access, map[string]any{"userId": staff.UserID})

	insights := a.Call("GET", "/events/"+e.id+"/insights", host.Access, nil).Expect(t, 200, "")
	if insights.Queries > 3 {
		t.Fatalf("insights took %d queries", insights.Queries)
	}
	in := insights.Data
	// ₦10,000 + ₦20,000 sold; the organizer absorbs 5% + ₦100 a ticket.
	if in["ticketsSold"] != float64(3) || in["checkedIn"] != float64(1) || in["buyers"] != float64(2) ||
		in["grossKobo"] != float64(3000000) || in["earningsKobo"] != float64(3000000-(2*35000+110000)) {
		t.Fatalf("insights: %v", in)
	}
	tiers := in["tiers"].([]any)
	if len(tiers) != 2 || tiers[0].(map[string]any)["sold"] != float64(2) || tiers[1].(map[string]any)["sold"] != float64(1) {
		t.Fatalf("tiers: %v", tiers)
	}
	if days := in["byDay"].([]any); len(days) != 1 || days[0].(map[string]any)["tickets"] != float64(3) {
		t.Fatalf("by day: %v", days)
	}

	sales := a.Call("GET", "/events/"+e.id+"/sales?limit=1", host.Access, nil).Expect(t, 200, "").Data
	if items := sales["items"].([]any); len(items) != 1 || sales["next"] == "" {
		t.Fatalf("sales page: %v", sales)
	}
	rest := a.Call("GET", "/events/"+e.id+"/sales?cursor="+sales["next"].(string), host.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(rest) != 1 {
		t.Fatalf("second page: %v", rest)
	}
	// The organizer's share: ₦10,000 less 2 × ₦350, and ₦20,000 less ₦1,100.
	shares := map[float64]bool{}
	for _, sale := range append(sales["items"].([]any), rest...) {
		shares[sale.(map[string]any)["organizerKobo"].(float64)] = true
	}
	if !shares[1000000-70000] || !shares[2000000-110000] {
		t.Fatalf("shares: %v", shares)
	}

	// Only the organizer: not door staff, not anyone else.
	a.Call("GET", "/events/"+e.id+"/insights", staff.Access, nil).Expect(t, 403, "FORBIDDEN")
	a.Call("GET", "/events/"+e.id+"/sales", other.Access, nil).Expect(t, 403, "FORBIDDEN")
	if status, _, _ := a.Download("/events/"+e.id+"/exports/attendees.csv", other.Access); status != 403 {
		t.Fatalf("someone else downloaded the guest list: %d", status)
	}

	status, header, body := a.Download("/events/"+e.id+"/exports/attendees.csv", host.Access)
	if status != 200 || !strings.HasPrefix(header.Get("Content-Type"), "text/csv") || !strings.Contains(header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("export: %d %v", status, header)
	}
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "Ticket code,") {
		t.Fatalf("attendees: %q", body)
	}
	if strings.Contains(body, ",=HYPERLINK") || !strings.Contains(body, "'=HYPERLINK") {
		t.Fatalf("a formula got into the export unescaped: %q", body)
	}
	status, _, body = a.Download("/events/"+e.id+"/exports/sales.csv", host.Access)
	if status != 200 || !strings.Contains(body, "20000.00") || len(strings.Split(strings.TrimSpace(body), "\n")) != 3 {
		t.Fatalf("sales export: %d %q", status, body)
	}
}
