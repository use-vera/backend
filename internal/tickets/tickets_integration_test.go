//go:build integration

package tickets_test

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/testapp"
)

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

type event struct {
	id, dateID, secondDateID string
	tiers                    []string
}

// newEvent publishes an event with the given tiers (name, price in kobo, quantity).
func newEvent(t *testing.T, a *testapp.App, host testapp.SignedIn, tiers []map[string]any, extra map[string]any) event {
	t.Helper()
	start := time.Now().Add(10 * 24 * time.Hour)
	body := map[string]any{
		"name": "Ticketed Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": iso(start), "endsAt": iso(start.Add(4 * time.Hour)), "tiers": tiers, "publish": true,
	}
	for k, v := range extra {
		body[k] = v
	}
	created := a.Call("POST", "/events", host.Access, body).Expect(t, 201, "")
	e := event{id: created.Data["event"].(map[string]any)["id"].(string), dateID: created.Data["date"].(map[string]any)["id"].(string)}
	if dates := created.Data["upcomingDates"].([]any); len(dates) > 1 {
		e.secondDateID = dates[1].(map[string]any)["id"].(string)
	}
	for _, tier := range created.Data["tiers"].([]any) {
		e.tiers = append(e.tiers, tier.(map[string]any)["id"].(string))
	}
	return e
}

func order(r testapp.Response) map[string]any { return r.Data["order"].(map[string]any) }

func remaining(t *testing.T, a *testapp.App, e event, dateID string, tier int) float64 {
	t.Helper()
	page := a.Call("GET", "/events/"+e.id+"?date="+dateID, "", nil).Expect(t, 200, "")
	return page.Data["tiers"].([]any)[tier].(map[string]any)["remaining"].(float64)
}

func TestFreeTicketsAreIssuedAtOnce(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "RSVP", "priceKobo": 0, "quantity": 50}}, nil)

	bought := a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 3}).Expect(t, 201, "")
	o := order(bought)
	if o["status"] != "paid" || len(o["ticketIds"].([]any)) != 3 || o["payment"] != nil || o["totalKobo"] != float64(0) {
		t.Fatalf("free order: %v", o)
	}
	if bought.Queries > 8 {
		t.Fatalf("a free checkout took %d queries", bought.Queries)
	}
	if left := remaining(t, a, e, e.dateID, 0); left != 47 {
		t.Fatalf("remaining after 3: %v", left)
	}

	wallet := a.Call("GET", "/me/tickets", fan.Access, nil).Expect(t, 200, "")
	if wallet.Queries != 1 {
		t.Fatalf("the wallet took %d queries", wallet.Queries)
	}
	dates := wallet.Data["dates"].([]any)
	if len(dates) != 1 {
		t.Fatalf("wallet: %v", dates)
	}
	date := dates[0].(map[string]any)
	tickets := date["tickets"].([]any)
	if date["dateId"] != e.dateID || len(tickets) != 3 {
		t.Fatalf("wallet date: %v", date)
	}

	// Each barcode is signed for this ticket and this date, and checks out
	// with only the public key, as a door scanner would.
	first := tickets[0].(map[string]any)
	payload, err := secure.VerifySigned(a.TicketPublicKey, first["barcode"].(string))
	if err != nil || len(payload) != 37 || payload[0] != 1 {
		t.Fatalf("barcode: %v (%d bytes)", err, len(payload))
	}
	if fmt.Sprintf("%x", payload[1:17]) != stripDashes(first["id"].(string)) || fmt.Sprintf("%x", payload[17:33]) != stripDashes(e.dateID) {
		t.Fatal("the barcode doesn't name this ticket and date")
	}
	forged := []byte(first["barcode"].(string))
	forged[3] ^= 1
	if _, err := secure.VerifySigned(a.TicketPublicKey, string(forged)); err == nil {
		t.Fatal("a tampered barcode passed")
	}
	if first["state"] != "upcoming" || len(first["code"].(string)) != 8 {
		t.Fatalf("ticket: %v", first)
	}

	page := a.Call("GET", "/events/"+e.id, fan.Access, nil).Expect(t, 200, "")
	if page.Data["viewer"].(map[string]any)["ticketCount"] != float64(3) {
		t.Fatal("the event page should know the fan has 3 tickets")
	}
	// Someone else can't open these tickets.
	other := a.SignUp("Other")
	a.Call("GET", "/tickets/"+first["id"].(string), other.Access, nil).Expect(t, 404, "TICKET_NOT_FOUND")
	a.Call("GET", "/orders/"+o["id"].(string), other.Access, nil).Expect(t, 404, "ORDER_NOT_FOUND")
}

func stripDashes(id string) string { return string(bytes.ReplaceAll([]byte(id), []byte("-"), nil)) }

func TestPayingForTickets(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 500000, "quantity": 20}}, map[string]any{"feeMode": "passed_on"})

	started := a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{
		"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 2, "returnUrl": "vera://checkout/done",
	}).Expect(t, 201, "")
	o := order(started)
	payment := o["payment"].(map[string]any)
	// Price is the server's: ₦5,000 plus Vera's 5% + ₦100 passed on, per seat.
	if o["status"] != "pending" || o["totalKobo"] != float64(1070000) || payment["authorizationUrl"] == nil {
		t.Fatalf("paid order: %v", o)
	}
	if left := remaining(t, a, e, e.dateID, 0); left != 18 {
		t.Fatalf("held seats should count as taken: %v left", left)
	}

	// Asking before paying changes nothing.
	orderID := o["id"].(string)
	if still := order(a.Call("POST", "/orders/"+orderID+"/verify", fan.Access, nil).Expect(t, 200, "")); still["status"] != "pending" {
		t.Fatalf("unpaid order: %v", still)
	}

	a.Paystack.Pay(payment["reference"].(string))
	paid := a.Call("POST", "/orders/"+orderID+"/verify", fan.Access, nil).Expect(t, 200, "")
	if order(paid)["status"] != "paid" || len(order(paid)["ticketIds"].([]any)) != 2 {
		t.Fatalf("after paying: %v", order(paid))
	}
	if paid.Queries > 10 {
		t.Fatalf("confirming a payment took %d queries", paid.Queries)
	}

	// The webhook arrives too, and the verify is repeated: still two tickets.
	body, signature := a.Paystack.Webhook(payment["reference"].(string))
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": signature}).Expect(t, 200, "")
	a.Call("POST", "/orders/"+orderID+"/verify", fan.Access, nil).Expect(t, 200, "")
	var issued int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM tickets WHERE order_id = $1", orderID).Scan(&issued)
	if issued != 2 {
		t.Fatalf("%d tickets issued for 2 seats", issued)
	}
	if left := remaining(t, a, e, e.dateID, 0); left != 18 {
		t.Fatalf("sold seats: %v left", left)
	}
}

func TestPaystackWebhooks(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 300000, "quantity": 20}}, nil)

	o := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 201, ""))
	reference := o["payment"].(map[string]any)["reference"].(string)
	a.Paystack.Pay(reference)
	body, signature := a.Paystack.Webhook(reference)

	// Forged or unsigned: refused, nothing issued.
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": "deadbeef"}).Expect(t, 401, "UNAUTHORIZED")
	a.Raw("POST", "/webhooks/paystack", body, nil).Expect(t, 401, "UNAUTHORIZED")
	if order(a.Call("GET", "/orders/"+o["id"].(string), fan.Access, nil).Expect(t, 200, ""))["status"] != "pending" {
		t.Fatal("a forged webhook issued tickets")
	}

	// Genuine: the tickets are issued without the app asking.
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": signature}).Expect(t, 200, "")
	if order(a.Call("GET", "/orders/"+o["id"].(string), fan.Access, nil).Expect(t, 200, ""))["status"] != "paid" {
		t.Fatal("the webhook didn't issue the tickets")
	}

	// A genuine webhook about a payment Vera doesn't know is acknowledged and recorded.
	unknown := []byte(`{"event":"charge.success","data":{"status":"success","reference":"NOT-OURS","amount":100,"currency":"NGN"}}`)
	a.Raw("POST", "/webhooks/paystack", unknown, map[string]string{"x-paystack-signature": testapp.Sign(unknown)}).Expect(t, 200, "")
	var outcome string
	a.Pool.QueryRow(context.Background(), "SELECT outcome FROM payment_events WHERE reference = 'NOT-OURS'").Scan(&outcome)
	if outcome != "unknown_reference" {
		t.Fatalf("outcome: %q", outcome)
	}
}

func TestTheWrongAmountIssuesNothing(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 300000, "quantity": 5}}, nil)

	o := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 201, ""))
	a.Paystack.PayAmount(o["payment"].(map[string]any)["reference"].(string), 100)
	settled := order(a.Call("POST", "/orders/"+o["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, ""))
	if settled["status"] != "refund_due" || len(settled["ticketIds"].([]any)) != 0 {
		t.Fatalf("underpaid order: %v", settled)
	}
	if left := remaining(t, a, e, e.dateID, 0); left != 5 {
		t.Fatalf("the seats should go back: %v left", left)
	}
}

func TestSeatsCantBeOversold(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	e := newEvent(t, a, host, []map[string]any{{"name": "Tiny room", "priceKobo": 0, "quantity": 10}}, nil)
	var fans []testapp.SignedIn
	for i := 0; i < 25; i++ {
		fans = append(fans, a.SignUp(fmt.Sprintf("Fan %d", i)))
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[int]int{}
	for _, fan := range fans {
		wg.Add(1)
		go func(token string) {
			defer wg.Done()
			r := a.Call("POST", "/events/"+e.id+"/checkout", token, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]})
			mu.Lock()
			got[r.Status]++
			mu.Unlock()
		}(fan.Access)
	}
	wg.Wait()
	var sold, tickets int
	a.Pool.QueryRow(context.Background(), "SELECT sold FROM tier_sales WHERE tier_id = $1", e.tiers[0]).Scan(&sold)
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM tickets WHERE tier_id = $1", e.tiers[0]).Scan(&tickets)
	if got[201] != 10 || got[409] != 15 || sold != 10 || tickets != 10 {
		t.Fatalf("25 racing for 10 seats: %v, sold %d, tickets %d", got, sold, tickets)
	}
}

func TestRetryingPayGivesTheSameOrder(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 300000, "quantity": 20}}, nil)
	body := map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 2}
	headers := map[string]string{"Idempotency-Key": "tap-123456789"}

	var wg sync.WaitGroup
	ids := make([]string, 4)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := a.CallWith("POST", "/events/"+e.id+"/checkout", fan.Access, body, headers)
			if r.Status == 201 {
				ids[i] = order(r)["id"].(string)
			}
		}(i)
	}
	wg.Wait()
	for _, id := range ids[1:] {
		if id != ids[0] || id == "" {
			t.Fatalf("four taps made different orders: %v", ids)
		}
	}
	if left := remaining(t, a, e, e.dateID, 0); left != 18 {
		t.Fatalf("one order should hold 2 seats: %v left", left)
	}
}

func TestHoldsRunOut(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	rival := a.SignUp("Rival")
	e := newEvent(t, a, host, []map[string]any{{"name": "Last seats", "priceKobo": 300000, "quantity": 2}}, nil)

	o := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 2}).Expect(t, 201, ""))
	a.Call("POST", "/events/"+e.id+"/checkout", rival.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 409, "SOLD_OUT")

	// The fan walks away; the hold runs out and the seats come back.
	a.Pool.Exec(context.Background(), "UPDATE orders SET expires_at = now() - interval '1 second' WHERE id = $1", o["id"])
	if _, err := a.Tickets.ExpireHolds(context.Background()); err != nil {
		t.Fatal(err)
	}
	if order(a.Call("GET", "/orders/"+o["id"].(string), fan.Access, nil).Expect(t, 200, ""))["status"] != "expired" {
		t.Fatal("the order should have expired")
	}
	rivalOrder := order(a.Call("POST", "/events/"+e.id+"/checkout", rival.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 2}).Expect(t, 201, ""))

	// The fan's payment lands late, after the rival took the seats: no
	// tickets, and the money is marked to go back.
	a.Paystack.Pay(o["payment"].(map[string]any)["reference"].(string))
	late := order(a.Call("POST", "/orders/"+o["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, ""))
	if late["status"] != "refund_due" || len(late["ticketIds"].([]any)) != 0 {
		t.Fatalf("late payment: %v", late)
	}

	// The rival backs out; their seats come back straight away.
	a.Call("POST", "/orders/"+rivalOrder["id"].(string)+"/cancel", rival.Access, nil).Expect(t, 200, "")
	if left := remaining(t, a, e, e.dateID, 0); left != 2 {
		t.Fatalf("after cancelling: %v left", left)
	}
	// And nobody else can cancel someone's order.
	a.Call("POST", "/orders/"+o["id"].(string)+"/cancel", rival.Access, nil).Expect(t, 404, "ORDER_NOT_FOUND")
}

func TestCheckoutRules(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e := newEvent(t, a, host, []map[string]any{
		{"name": "Regular", "priceKobo": 300000, "quantity": 20},
		{"name": "Early", "priceKobo": 200000, "quantity": 20, "availableFrom": iso(time.Now().Add(24 * time.Hour))},
	}, nil)
	other := newEvent(t, a, host, []map[string]any{{"name": "Elsewhere", "priceKobo": 0, "quantity": 5}}, nil)
	checkout := func(body map[string]any) testapp.Response {
		return a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, body)
	}
	checkout(map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 11}).Expect(t, 400, "VALIDATION_FAILED")
	checkout(map[string]any{"dateId": e.dateID, "tierId": e.tiers[1]}).Expect(t, 409, "NOT_ON_SALE_YET")
	checkout(map[string]any{"dateId": other.dateID, "tierId": e.tiers[0]}).Expect(t, 404, "EVENT_NOT_FOUND")
	checkout(map[string]any{"dateId": e.dateID, "tierId": other.tiers[0]}).Expect(t, 404, "EVENT_NOT_FOUND")
	checkout(map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "returnUrl": "https://evil.example/steal"}).Expect(t, 400, "VALIDATION_FAILED")
	checkout(map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "priceKobo": 1}).Expect(t, 400, "UNKNOWN_FIELD")
	a.CallWith("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]},
		map[string]string{"Idempotency-Key": "x"}).Expect(t, 400, "VALIDATION_FAILED")

	// Paystack down: nothing charged, seats back.
	a.Paystack.FailInitialize = true
	checkout(map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 3}).Expect(t, 502, "PAYMENT_START_FAILED")
	if left := remaining(t, a, e, e.dateID, 0); left != 20 {
		t.Fatalf("seats after a failed start: %v", left)
	}

	// A draft event sells nothing.
	start := time.Now().Add(5 * 24 * time.Hour)
	draft := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Draft", "address": "x x", "latitude": 6.4, "longitude": 3.4, "startsAt": iso(start), "endsAt": iso(start.Add(time.Hour)),
		"tiers": []map[string]any{{"name": "A", "priceKobo": 0, "quantity": 5}},
	}).Expect(t, 201, "")
	a.Call("POST", "/events/"+draft.Data["event"].(map[string]any)["id"].(string)+"/checkout", fan.Access, map[string]any{
		"dateId": draft.Data["date"].(map[string]any)["id"], "tierId": draft.Data["tiers"].([]any)[0].(map[string]any)["id"],
	}).Expect(t, 404, "EVENT_NOT_FOUND")
}

func TestEachDateSellsItsOwnTickets(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	start := time.Now().Add(10 * 24 * time.Hour)
	e := newEvent(t, a, host, []map[string]any{{"name": "Entry", "priceKobo": 0, "quantity": 3}}, map[string]any{
		"recurrence": map[string]any{"kind": "weekly", "until": start.AddDate(0, 0, 21).Format(time.DateOnly)},
	})
	a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0], "quantity": 3}).Expect(t, 201, "")
	a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 409, "SOLD_OUT")
	// The next week is untouched.
	a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.secondDateID, "tierId": e.tiers[0]}).Expect(t, 201, "")

	dates := a.Call("GET", "/me/tickets", fan.Access, nil).Expect(t, 200, "").Data["dates"].([]any)
	if len(dates) != 2 || dates[0].(map[string]any)["dateId"] != e.dateID || len(dates[1].(map[string]any)["tickets"].([]any)) != 1 {
		t.Fatalf("wallet should group by date: %v", dates)
	}

	// Holding tickets for a date to come blocks deleting the account.
	check := a.Call("GET", "/me/deletion", fan.Access, nil).Expect(t, 200, "")
	if check.Data["canDelete"] != false || check.Data["blockers"].([]any)[0].(map[string]any)["code"] != "UPCOMING_TICKETS" {
		t.Fatalf("deletion check: %v", check.Data)
	}
}

func TestOrdersProtectTheirEventAndDate(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	start := time.Now().Add(10 * 24 * time.Hour)
	e := newEvent(t, a, host, []map[string]any{{"name": "Regular", "priceKobo": 300000, "quantity": 10}}, map[string]any{
		"recurrence": map[string]any{"kind": "weekly", "until": start.AddDate(0, 0, 14).Format(time.DateOnly)},
	})

	// An abandoned checkout still ties the event down: deleting is refused
	// cleanly, not with a database error.
	o := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.secondDateID, "tierId": e.tiers[0]}).Expect(t, 201, ""))
	a.Call("POST", "/orders/"+o["id"].(string)+"/cancel", fan.Access, nil).Expect(t, 200, "")
	a.Call("DELETE", "/events/"+e.id, host.Access, nil).Expect(t, 409, "TICKETS_SOLD")
	a.Call("PATCH", "/events/"+e.id, host.Access, map[string]any{
		"tiers": []map[string]any{{"name": "Replacement", "priceKobo": 300000, "quantity": 10}},
	}).Expect(t, 409, "TIER_HAS_SALES")

	// Someone part-way through paying...
	pending := order(a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tiers[0]}).Expect(t, 201, ""))

	// ...when the date is called off: money that arrives after gets no
	// tickets and is marked to go back.
	a.Call("POST", "/events/"+e.id+"/dates/"+e.dateID+"/cancel", host.Access, nil).Expect(t, 200, "")
	a.Paystack.Pay(pending["payment"].(map[string]any)["reference"].(string))
	settled := order(a.Call("POST", "/orders/"+pending["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, ""))
	if settled["status"] != "refund_due" || len(settled["ticketIds"].([]any)) != 0 {
		t.Fatalf("paid for a cancelled date: %v", settled)
	}
}
