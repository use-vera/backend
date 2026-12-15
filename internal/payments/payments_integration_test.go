//go:build integration

package payments_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
)

type show struct {
	a                     *testapp.App
	eventID, dateID, tier string
}

func newShow(t *testing.T) show {
	t.Helper()
	a := testapp.New(t)
	host := a.SignUp("Host")
	start := time.Now().Add(10 * 24 * time.Hour)
	made := a.Call("POST", "/events", host.Access, map[string]any{"name": "Paid Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(4 * time.Hour).UTC().Format(time.RFC3339), "publish": true,
		"tiers": []map[string]any{{"name": "Regular", "priceKobo": 500000, "quantity": 5}}}).Expect(t, 201, "").Data
	return show{a, made["event"].(map[string]any)["id"].(string), made["date"].(map[string]any)["id"].(string), made["tiers"].([]any)[0].(map[string]any)["id"].(string)}
}

func (s show) buy(who testapp.SignedIn, payWith map[string]any) testapp.Response {
	body := map[string]any{"dateId": s.dateID, "tierId": s.tier, "quantity": 1}
	if payWith != nil {
		body["payWith"] = payWith
	}
	return s.a.Call("POST", "/events/"+s.eventID+"/checkout", who.Access, body)
}

func (s show) left(t *testing.T) float64 {
	return s.a.Call("GET", "/events/"+s.eventID, "", nil).Expect(t, 200, "").Data["tiers"].([]any)[0].(map[string]any)["remaining"].(float64)
}

func order(r testapp.Response) map[string]any { return r.Data["order"].(map[string]any) }
func reference(o map[string]any) string {
	return o["payment"].(map[string]any)["reference"].(string)
}

func visa(code, signature string) map[string]any {
	return map[string]any{"authorization_code": code, "signature": signature, "channel": "card", "reusable": true, "brand": "Visa",
		"last4": "4081", "exp_month": "12", "exp_year": "2031", "bank": "TEST BANK", "card_type": "visa "}
}

func cards(t *testing.T, a *testapp.App, who testapp.SignedIn) []any {
	t.Helper()
	return a.Call("GET", "/me/payment-options", who.Access, nil).Expect(t, 200, "").Data["cards"].([]any)
}

// withCard has someone buy a ticket and keep their card; it returns the card's id.
func (s show) withCard(t *testing.T, who testapp.SignedIn) (string, float64) {
	t.Helper()
	first := order(s.buy(who, map[string]any{"method": "card", "saveCard": true}).Expect(t, 201, ""))
	s.a.Paystack.PayByCard(reference(first), visa("AUTH_"+who.UserID, "SIG_"+who.UserID))
	s.a.Call("POST", "/orders/"+first["id"].(string)+"/verify", who.Access, nil).Expect(t, 200, "")
	saved := cards(t, s.a, who)
	if len(saved) != 1 {
		t.Fatalf("cards: %v", saved)
	}
	return saved[0].(map[string]any)["id"].(string), first["totalKobo"].(float64)
}

func TestChoosingHowToPay(t *testing.T) {
	s := newShow(t)
	fan := s.a.SignUp("Fan")
	for method, channel := range map[string]string{"card": "card", "transfer": "bank_transfer", "ussd": "ussd", "bank": "bank"} {
		placed := order(s.buy(fan, map[string]any{"method": method}).Expect(t, 201, ""))
		got := s.a.Paystack.ChannelsFor(reference(placed))
		s.a.Call("POST", "/orders/"+placed["id"].(string)+"/cancel", fan.Access, nil).Expect(t, 200, "")
		if len(got) != 1 || got[0] != channel {
			t.Fatalf("%s opened on %v", method, got)
		}
	}
	// Left to Paystack's page, it offers everything.
	if got := s.a.Paystack.ChannelsFor(reference(order(s.buy(fan, nil).Expect(t, 201, "")))); len(got) != 0 {
		t.Fatalf("limited to %v", got)
	}
	// A choice that can't work holds no seat.
	before := s.left(t)
	s.buy(fan, map[string]any{"method": "cowries"}).Expect(t, 400, "VALIDATION_FAILED")
	s.buy(fan, map[string]any{"cardId": "nope"}).Expect(t, 404, "CARD_NOT_FOUND")
	if got := s.left(t); got != before {
		t.Fatalf("seats: %v → %v", before, got)
	}
	options := s.a.Call("GET", "/me/payment-options", fan.Access, nil).Expect(t, 200, "").Data
	if len(options["methods"].([]any)) != 4 || options["canSaveCard"] != true || len(options["cards"].([]any)) != 0 {
		t.Fatalf("options: %v", options)
	}
	s.a.Call("GET", "/me/payment-options", "", nil).Expect(t, 401, "UNAUTHORIZED")
}

func TestOnlyCardsPeopleAskToKeepAreKept(t *testing.T) {
	s := newShow(t)
	fan := s.a.SignUp("Fan")
	// Not asked: not kept.
	quiet := order(s.buy(fan, map[string]any{"method": "card"}).Expect(t, 201, ""))
	s.a.Paystack.PayByCard(reference(quiet), visa("AUTH_quiet", "SIG_quiet"))
	s.a.Call("POST", "/orders/"+quiet["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, "")
	if got := cards(t, s.a, fan); len(got) != 0 {
		t.Fatalf("kept without asking: %v", got)
	}
	// Asked, and confirmed by the webhook: kept, once, without its token.
	asked := order(s.buy(fan, map[string]any{"method": "card", "saveCard": true}).Expect(t, 201, ""))
	s.a.Paystack.PayByCard(reference(asked), visa("AUTH_one", "SIG_one"))
	for range 2 {
		body, signature := s.a.Paystack.Webhook(reference(asked))
		s.a.Raw("POST", "/webhooks/paystack", body, map[string]string{"X-Paystack-Signature": signature}).Expect(t, 200, "")
	}
	s.a.Call("POST", "/orders/"+asked["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, "")
	got := cards(t, s.a, fan)
	if len(got) != 1 {
		t.Fatalf("cards: %v", got)
	}
	card := got[0].(map[string]any)
	if card["brand"] != "visa" || card["last4"] != "4081" || card["expired"] != false || len(card) != 7 {
		t.Fatalf("card: %v", card)
	}
	var sealed string
	s.a.Pool.QueryRow(context.Background(), "SELECT token_sealed FROM saved_cards WHERE id = $1", card["id"]).Scan(&sealed)
	if sealed == "" || len(sealed) < 40 || fmt.Sprint(card) == sealed {
		t.Fatalf("the token isn't sealed: %q", sealed)
	}
	// The same card again is the same card; one that can't be reused isn't
	// kept, and odd details never stop the ticket.
	again := order(s.buy(fan, map[string]any{"method": "card", "saveCard": true}).Expect(t, 201, ""))
	s.a.Paystack.PayByCard(reference(again), visa("AUTH_two", "SIG_one"))
	s.a.Call("POST", "/orders/"+again["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, "")
	odd := order(s.buy(fan, map[string]any{"method": "card", "saveCard": true}).Expect(t, 201, ""))
	s.a.Paystack.PayByCard(reference(odd), map[string]any{"authorization_code": "AUTH_odd", "signature": nil, "channel": "card", "reusable": false, "exp_month": 12, "last4": 4081})
	if paid := order(s.a.Call("POST", "/orders/"+odd["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, "")); paid["status"] != "paid" {
		t.Fatalf("an odd card stopped the ticket: %v", paid)
	}
	if got := cards(t, s.a, fan); len(got) != 1 || got[0].(map[string]any)["id"] != card["id"] {
		t.Fatalf("after the same card again: %v", got)
	}
}

func TestPayingWithASavedCard(t *testing.T) {
	s := newShow(t)
	fan, thief := s.a.SignUp("Fan"), s.a.SignUp("Thief")
	card, total := s.withCard(t, fan)
	pay := map[string]any{"cardId": card, "amountKobo": total}

	// Only for exactly what they were shown, and it says what it should be.
	for _, shown := range []any{nil, 0, total - 1} {
		off := s.buy(fan, map[string]any{"cardId": card, "amountKobo": shown}).Expect(t, 409, "AMOUNT_CHANGED")
		if off.Details["amountKobo"] != total {
			t.Fatalf("details: %v", off.Details)
		}
	}
	if s.a.Paystack.Charges != 0 {
		t.Fatal("charged an amount nobody saw")
	}

	// One tap: paid, with the ticket, and no page to visit.
	bought := order(s.buy(fan, pay).Expect(t, 201, ""))
	if bought["status"] != "paid" || len(bought["ticketIds"].([]any)) != 1 || s.a.Paystack.Charges != 1 {
		t.Fatalf("one tap: %v after %d charges", bought, s.a.Paystack.Charges)
	}
	// Somebody else's card isn't there for them.
	s.buy(thief, pay).Expect(t, 404, "CARD_NOT_FOUND")
	s.a.Call("DELETE", "/me/cards/"+card, thief.Access, nil).Expect(t, 404, "CARD_NOT_FOUND")

	// Declined, or refused outright: nothing held, nothing charged.
	before := s.left(t)
	for _, answer := range []string{"failed", "refused"} {
		s.a.Paystack.ChargeAnswer = answer
		s.buy(fan, pay).Expect(t, 402, "CARD_DECLINED")
	}
	if got := s.left(t); got != before || s.a.Paystack.Charges != 1 {
		t.Fatalf("after declines: %v → %v seats, %d charges", before, got, s.a.Paystack.Charges)
	}

	// The bank wants a look: the buyer gets its page, and can finish there.
	s.a.Paystack.ChargeAnswer = "paused"
	paused := order(s.buy(fan, pay).Expect(t, 201, ""))
	if paused["status"] != "pending" || paused["payment"].(map[string]any)["authorizationUrl"] != "https://checkout.paystack.com/resume/"+reference(paused) {
		t.Fatalf("paused: %v", paused)
	}
	s.a.Paystack.Pay(reference(paused))
	if done := order(s.a.Call("POST", "/orders/"+paused["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, "")); done["status"] != "paid" {
		t.Fatalf("after the bank's page: %v", done)
	}

	// Charged, but the answer was lost: it's still waiting, never failed, and
	// checking finds the money.
	s.a.Paystack.ChargeAnswer = "silence"
	lost := order(s.buy(fan, pay).Expect(t, 201, ""))
	if lost["status"] != "pending" || lost["payment"].(map[string]any)["authorizationUrl"] != nil {
		t.Fatalf("no answer: %v", lost)
	}
	if found := order(s.a.Call("POST", "/orders/"+lost["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, "")); found["status"] != "paid" {
		t.Fatalf("after checking: %v", found)
	}

	// An expired card is refused before anything is held.
	s.a.Pool.Exec(context.Background(), "UPDATE saved_cards SET exp_month = 1, exp_year = 2024 WHERE id = $1", card)
	s.buy(fan, pay).Expect(t, 409, "CARD_EXPIRED")

	// Removed: gone here, and Paystack is told.
	s.a.Call("DELETE", "/me/cards/"+card, fan.Access, nil).Expect(t, 200, "")
	if got := cards(t, s.a, fan); len(got) != 0 || len(s.a.Paystack.Deactivated) != 1 || s.a.Paystack.Deactivated[0] != "AUTH_"+fan.UserID {
		t.Fatalf("after removing: %v, deactivated %v", got, s.a.Paystack.Deactivated)
	}
	s.buy(fan, pay).Expect(t, 404, "CARD_NOT_FOUND")
}

func TestTappingTwiceChargesOnce(t *testing.T) {
	s := newShow(t)
	fan := s.a.SignUp("Fan")
	card, total := s.withCard(t, fan)
	body := map[string]any{"dateId": s.dateID, "tierId": s.tier, "quantity": 1, "payWith": map[string]any{"cardId": card, "amountKobo": total}}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.a.CallWith("POST", "/events/"+s.eventID+"/checkout", fan.Access, body, map[string]string{"Idempotency-Key": "one-tap-1234"})
		}()
	}
	wg.Wait()
	if s.a.Paystack.Charges != 1 {
		t.Fatalf("charged %d times", s.a.Paystack.Charges)
	}
}

func TestDeletingAnAccountForgetsItsCards(t *testing.T) {
	a := testapp.New(t)
	fan := a.SignUp("Fan")
	ctx := context.Background()
	if _, err := a.Pool.Exec(ctx, `INSERT INTO saved_cards (id, user_id, signature, token_sealed, last4, exp_month, exp_year)
		VALUES (gen_random_uuid(), $1, 'SIG', 'v1.x', '4081', 12, 2031)`, fan.UserID); err != nil {
		t.Fatal(err)
	}
	a.Call("POST", "/me/deletion/code", fan.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/me/deletion", fan.Access, map[string]any{"code": a.Outbox.Code(t, fan.Email)}).Expect(t, 200, "")
	var left int
	a.Pool.QueryRow(ctx, "SELECT count(*) FROM saved_cards WHERE user_id = $1", fan.UserID).Scan(&left)
	if left != 0 {
		t.Fatalf("%d cards left behind", left)
	}
}
