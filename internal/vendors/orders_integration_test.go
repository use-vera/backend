//go:build integration

package vendors_test

import (
	"context"
	"sync"
	"testing"

	"github.com/use-vera/backend/internal/testapp"
)

// market is an event that's on now, with one confirmed (free) stall.
type market struct {
	a       *testapp.App
	host    testapp.SignedIn
	vendor  testapp.SignedIn
	eventID string
	stallID string
	items   map[string]map[string]any
}

func openMarket(t *testing.T) market {
	t.Helper()
	a := testapp.New(t)
	m := market{a: a, host: a.SignUp("Host"), vendor: a.SignUp("Ada"), items: map[string]map[string]any{}}
	m.eventID = publish(t, a, m.host)
	vendorID := becomeVendor(t, a, m.vendor, "Ada's Kitchen")
	for _, item := range []map[string]any{
		{"kind": "made_to_order", "name": "Beef suya", "priceKobo": 300000, "variants": []map[string]any{{"name": "Regular"}, {"name": "Large"}}},
		{"kind": "ready_stock", "name": "Logo tee", "priceKobo": 1000000, "variants": []map[string]any{{"name": "M", "stock": 2}}},
		{"kind": "made_to_order", "name": "Palm wine", "priceKobo": 200000, "adultOnly": true},
	} {
		made := a.Call("POST", "/me/vendor/items", m.vendor.Access, item).Expect(t, 201, "").Data["item"].(map[string]any)
		m.items[made["name"].(string)] = made
	}
	typeID := plan(t, a, m.host, m.eventID, false, map[string]any{"name": "Free table", "category": "food", "feeKobo": 0, "quantity": 3})["types"].([]any)[0].(map[string]any)["id"]
	m.stallID = stall(a.Call("POST", "/events/"+m.eventID+"/stalls", m.host.Access, map[string]any{"vendorId": vendorID, "stallTypeId": typeID}).Expect(t, 201, ""))["id"].(string)
	a.Call("POST", "/stalls/"+m.stallID+"/accept", m.vendor.Access, nil).Expect(t, 200, "")
	return m
}

func (m market) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := m.a.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (m market) start(t *testing.T) {
	m.exec(t, "UPDATE event_occurrences SET starts_at = now() - interval '1 hour', ends_at = now() + interval '4 hours' WHERE event_id = $1", m.eventID)
}

func (m market) open(t *testing.T) {
	m.a.Call("PUT", "/stalls/"+m.stallID+"/open", m.vendor.Access, map[string]any{"open": true}).Expect(t, 200, "")
}

// guest signs someone up with a ticket.
func (m market) guest(t *testing.T, name string) testapp.SignedIn {
	t.Helper()
	who := m.a.SignUp(name)
	page := m.a.Call("GET", "/events/"+m.eventID, who.Access, nil).Expect(t, 200, "").Data
	m.a.Call("POST", "/events/"+m.eventID+"/checkout", who.Access, map[string]any{
		"dateId": page["date"].(map[string]any)["id"], "tierId": page["tiers"].([]any)[0].(map[string]any)["id"], "quantity": 1}).Expect(t, 201, "")
	return who
}

func (m market) line(name string, option, quantity int) map[string]any {
	item := m.items[name]
	return map[string]any{"itemId": item["id"], "variantId": item["variants"].([]any)[option].(map[string]any)["id"], "quantity": quantity}
}

func (m market) order(who testapp.SignedIn, total int, lines ...map[string]any) testapp.Response {
	return m.a.Call("POST", "/stalls/"+m.stallID+"/orders", who.Access, map[string]any{"items": lines, "itemsKobo": total})
}

func orderOf(r testapp.Response) map[string]any { return r.Data["order"].(map[string]any) }

// pay pays an order and returns it as the buyer then sees it.
func (m market) pay(t *testing.T, who testapp.SignedIn, order map[string]any) map[string]any {
	t.Helper()
	m.a.Paystack.Pay(order["payment"].(map[string]any)["reference"].(string))
	return orderOf(m.a.Call("POST", "/stall-orders/"+order["id"].(string)+"/verify", who.Access, nil).Expect(t, 200, ""))
}

func (m market) stock(t *testing.T) float64 {
	t.Helper()
	for _, raw := range m.a.Call("GET", "/stalls/"+m.stallID+"/desk", m.vendor.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
		if item := raw.(map[string]any); item["name"] == "Logo tee" {
			return item["variants"].([]any)[0].(map[string]any)["stock"].(float64)
		}
	}
	t.Fatal("no tee")
	return 0
}

func TestWhoSeesStallsAndWhenTheyCanOrder(t *testing.T) {
	m := openMarket(t)
	guest, stranger := m.guest(t, "Guest"), m.a.SignUp("Stranger")
	menu, orders := "/stalls/"+m.stallID+"/menu", "/stalls/"+m.stallID+"/open"

	// Browsing needs a ticket (or to run the event), and starts once a stall is confirmed.
	m.a.Call("GET", "/events/"+m.eventID+"/menu", stranger.Access, nil).Expect(t, 403, "TICKET_NEEDED")
	m.a.Call("GET", menu, stranger.Access, nil).Expect(t, 403, "TICKET_NEEDED")
	m.a.Call("GET", "/events/"+m.eventID+"/menu", m.host.Access, nil).Expect(t, 200, "")
	listed := m.a.Call("GET", "/events/"+m.eventID+"/menu", guest.Access, nil).Expect(t, 200, "").Data["stalls"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["open"] != false || listed[0].(map[string]any)["itemCount"] != float64(3) {
		t.Fatalf("stalls: %v", listed)
	}
	if page := m.a.Call("GET", menu, guest.Access, nil).Expect(t, 200, "").Data; page["canOrder"] != false || page["whyNot"] != "You can order once the event starts." {
		t.Fatalf("before the event: %v", page)
	}
	m.order(guest, 300000, m.line("Beef suya", 0, 1)).Expect(t, 409, "NOT_STARTED")
	m.a.Call("PUT", orders, m.vendor.Access, map[string]any{"open": true}).Expect(t, 409, "TOO_EARLY")

	m.start(t)
	m.order(guest, 300000, m.line("Beef suya", 0, 1)).Expect(t, 409, "STALL_CLOSED")
	// Only the vendor opens it.
	m.a.Call("PUT", orders, guest.Access, map[string]any{"open": true}).Expect(t, 404, "STALL_NOT_FOUND")
	m.a.Call("PUT", orders, m.host.Access, map[string]any{"open": true}).Expect(t, 404, "STALL_NOT_FOUND")
	m.open(t)
	if page := m.a.Call("GET", menu, guest.Access, nil).Expect(t, 200, "").Data; page["canOrder"] != true {
		t.Fatalf("open: %v", page)
	}
	m.order(stranger, 300000, m.line("Beef suya", 0, 1)).Expect(t, 403, "TICKET_NEEDED")

	// What the vendor isn't bringing is gone; what ran out can't be ordered.
	change := func(name string, offered, soldOut bool) {
		m.a.Call("PUT", "/stalls/"+m.stallID+"/menu/"+m.items[name]["id"].(string), m.vendor.Access, map[string]any{"offered": offered, "soldOut": soldOut}).Expect(t, 200, "")
	}
	change("Palm wine", false, false)
	change("Beef suya", true, true)
	if items := m.a.Call("GET", menu, guest.Access, nil).Expect(t, 200, "").Data["items"].([]any); len(items) != 2 {
		t.Fatalf("menu: %v", items)
	}
	m.order(guest, 200000, m.line("Palm wine", 0, 1)).Expect(t, 409, "ITEM_UNAVAILABLE")
	m.order(guest, 300000, m.line("Beef suya", 0, 1)).Expect(t, 409, "ITEM_UNAVAILABLE")
	change("Beef suya", true, false)
	m.order(guest, 300000, m.line("Beef suya", 0, 1)).Expect(t, 201, "")
	m.a.Call("PUT", "/stalls/"+m.stallID+"/menu/"+m.items["Beef suya"]["id"].(string), guest.Access, map[string]any{"offered": false}).Expect(t, 404, "STALL_NOT_FOUND")

	// The date ending closes it by itself.
	m.exec(t, "UPDATE event_occurrences SET ends_at = now() - interval '1 minute' WHERE event_id = $1", m.eventID)
	m.order(guest, 300000, m.line("Beef suya", 0, 1)).Expect(t, 409, "EVENT_OVER")
	if desk := m.a.Call("GET", "/stalls/"+m.stallID+"/desk", m.vendor.Access, nil).Expect(t, 200, "").Data; desk["open"] != false || desk["canOpen"] != false {
		t.Fatalf("after the event: %v", desk)
	}
}

func TestAnOrderFromMenuToHandover(t *testing.T) {
	m := openMarket(t)
	ctx := context.Background()
	guest, other := m.guest(t, "Guest"), m.guest(t, "Other")
	m.start(t)
	m.open(t)

	// The price shown has to match the menu's, and quantities are bounded.
	m.order(guest, 1, m.line("Beef suya", 0, 1)).Expect(t, 409, "PRICE_CHANGED")
	m.order(guest, 300000, m.line("Beef suya", 0, 0)).Expect(t, 400, "VALIDATION_FAILED")
	m.order(guest, 600000, m.line("Beef suya", 0, 1), m.line("Beef suya", 0, 1)).Expect(t, 400, "VALIDATION_FAILED")

	made := orderOf(m.order(guest, 800000, m.line("Beef suya", 1, 2), m.line("Palm wine", 0, 1)).Expect(t, 201, ""))
	// ₦8,000 plus Paystack's 1.5% + ₦100 on the whole payment.
	if made["status"] != "pending" || made["amountKobo"] != float64(822400) || made["code"] != nil {
		t.Fatalf("order: %v", made)
	}
	id := made["id"].(string)
	m.a.Call("GET", "/stall-orders/"+id, other.Access, nil).Expect(t, 404, "ORDER_NOT_FOUND")
	m.a.Call("GET", "/stall-orders/"+id, m.vendor.Access, nil).Expect(t, 404, "ORDER_NOT_FOUND")

	paid := m.pay(t, guest, made)
	code := paid["code"].(string)
	if paid["status"] != "paid" || paid["number"] != float64(1) || len(code) != 6 {
		t.Fatalf("paid: %v", paid)
	}
	if got := pending(t, m.a, m.vendor); got != 800000 {
		t.Fatalf("the vendor gets the full price: %v", got)
	}
	// Paying twice (verify and the webhook) counts once.
	m.pay(t, guest, made)
	if got := pending(t, m.a, m.vendor); got != 800000 {
		t.Fatalf("counted twice: %v", got)
	}

	queue := m.a.Call("GET", "/stalls/"+m.stallID+"/orders", m.vendor.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	first := queue[0].(map[string]any)
	if len(queue) != 1 || first["buyerName"] != "Guest" || first["code"] != nil || first["amountKobo"] != nil {
		t.Fatalf("the vendor's view has no code: %v", queue)
	}
	m.a.Call("POST", "/stall-orders/"+id+"/start", guest.Access, nil).Expect(t, 404, "ORDER_NOT_FOUND")
	m.a.Call("POST", "/stall-orders/"+id+"/start", m.vendor.Access, nil).Expect(t, 200, "")
	m.a.Call("POST", "/stall-orders/"+id+"/start", m.vendor.Access, nil).Expect(t, 409, "WRONG_STAGE")
	m.a.Call("POST", "/stall-orders/"+id+"/ready", m.vendor.Access, nil).Expect(t, 200, "")
	inbox := m.a.Call("GET", "/me/notifications", guest.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if inbox[0].(map[string]any)["title"] != "Order #1 is ready" {
		t.Fatalf("told it's ready: %v", inbox[0])
	}

	m.a.Call("POST", "/stalls/"+m.stallID+"/collect", m.vendor.Access, map[string]any{"code": "ZZZZZZ"}).Expect(t, 404, "CODE_NOT_FOUND")
	m.a.Call("POST", "/stalls/"+m.stallID+"/collect", guest.Access, map[string]any{"code": code}).Expect(t, 404, "STALL_NOT_FOUND")
	handed := orderOf(m.a.Call("POST", "/stalls/"+m.stallID+"/collect", m.vendor.Access, map[string]any{"code": " " + code[:3] + "-" + code[3:]}).Expect(t, 200, ""))
	if handed["status"] != "collected" {
		t.Fatalf("handed over: %v", handed)
	}
	m.a.Call("POST", "/stalls/"+m.stallID+"/collect", m.vendor.Access, map[string]any{"code": code}).Expect(t, 409, "ALREADY_COLLECTED")
	m.a.Call("POST", "/stall-orders/"+id+"/refund", m.vendor.Access, nil).Expect(t, 409, "WRONG_STAGE")

	// Once the date has been over a while, the sale can be withdrawn.
	m.exec(t, "UPDATE event_occurrences SET starts_at = now() - interval '6 hours', ends_at = now() - interval '2 hours' WHERE event_id = $1", m.eventID)
	if _, err := m.a.Vendors.SettleOrders(0)(ctx); err != nil {
		t.Fatal(err)
	}
	wallet := m.a.Call("GET", "/me/wallet", m.vendor.Access, nil).Expect(t, 200, "").Data
	if wallet["availableKobo"] != float64(800000) || wallet["pendingKobo"] != float64(0) {
		t.Fatalf("settled: %v", wallet)
	}
}

func TestOrderStockIsHeldAndGivenBack(t *testing.T) {
	m := openMarket(t)
	ctx := context.Background()
	m.start(t)
	m.open(t)
	guests := []testapp.SignedIn{m.guest(t, "One"), m.guest(t, "Two"), m.guest(t, "Three"), m.guest(t, "Four")}

	// Four people, two tees, all at once: two get one.
	results := make([]testapp.Response, len(guests))
	var wg sync.WaitGroup
	for i, who := range guests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = m.order(who, 1000000, m.line("Logo tee", 0, 1))
		}()
	}
	wg.Wait()
	var won []int
	for i, r := range results {
		if r.Status == 201 {
			won = append(won, i)
		} else {
			r.Expect(t, 409, "ITEM_UNAVAILABLE")
		}
	}
	if len(won) != 2 || m.stock(t) != 0 {
		t.Fatalf("%d got a tee, %v left", len(won), m.stock(t))
	}
	one, two := guests[won[0]], guests[won[1]]
	oneOrder, twoOrder := orderOf(results[won[0]]), orderOf(results[won[1]])

	// Cancelling gives it back; a lapsed hold does too.
	m.a.Call("POST", "/stall-orders/"+oneOrder["id"].(string)+"/cancel", one.Access, nil).Expect(t, 200, "")
	m.a.Call("POST", "/stall-orders/"+oneOrder["id"].(string)+"/cancel", one.Access, nil).Expect(t, 409, "WRONG_STAGE")
	m.exec(t, "UPDATE stall_orders SET expires_at = now() - interval '1 minute' WHERE id = $1", twoOrder["id"])
	if _, err := m.a.Vendors.ExpireOrders(ctx); err != nil {
		t.Fatal(err)
	}
	if got := m.stock(t); got != 2 {
		t.Fatalf("stock back: %v", got)
	}

	// A late payment is kept while there's stock: ready stock needs no making.
	if late := m.pay(t, two, twoOrder); late["status"] != "ready" || m.stock(t) != 1 {
		t.Fatalf("late but there's stock: %v, %v left", late, m.stock(t))
	}
	// With none left it goes back, and the vendor is owed nothing for it.
	m.order(guests[0], 1000000, m.line("Logo tee", 0, 1)).Expect(t, 201, "")
	before := pending(t, m.a, m.vendor)
	if late := m.pay(t, one, oneOrder); late["status"] != "refund_due" {
		t.Fatalf("late with no stock: %v", late)
	}
	if got := pending(t, m.a, m.vendor); got != before {
		t.Fatalf("a late payment touched the vendor: %v → %v", before, got)
	}
	if _, err := m.a.Vendors.SendOrderRefunds(ctx); err != nil {
		t.Fatal(err)
	}
	if got := m.a.Paystack.RefundedFor(oneOrder["payment"].(map[string]any)["reference"].(string)); float64(got) != oneOrder["amountKobo"] {
		t.Fatalf("refunded %v of %v", got, oneOrder["amountKobo"])
	}

	// A vendor editing while someone buys doesn't put sold stock back.
	tee := m.items["Logo tee"]
	m.a.Call("PATCH", "/me/vendor/items/"+tee["id"].(string), m.vendor.Access, map[string]any{"kind": "ready_stock", "name": "Logo tee", "priceKobo": 1000000,
		"variants": []map[string]any{{"name": "M", "stock": 7, "stockWas": 2}}}).Expect(t, 200, "")
	if got := m.stock(t); got != 5 {
		t.Fatalf("five more on top of none: %v", got)
	}
	// The option kept its id, so a menu opened before the edit still works.
	m.order(two, 1000000, m.line("Logo tee", 0, 1)).Expect(t, 201, "")
}

func TestOrdersThatArentFulfilled(t *testing.T) {
	m := openMarket(t)
	ctx := context.Background()
	guest := m.guest(t, "Guest")
	m.start(t)
	m.open(t)
	buy := func() map[string]any {
		return m.pay(t, guest, orderOf(m.order(guest, 300000, m.line("Beef suya", 0, 1)).Expect(t, 201, "")))
	}
	refunds := func() {
		t.Helper()
		if _, err := m.a.Vendors.SendOrderRefunds(ctx); err != nil {
			t.Fatal(err)
		}
	}
	const paystackFee = 14650 // 1.5% of ₦3,100 (what the buyer paid, about) + ₦100
	// The vendor ran out: the buyer gets everything back, the vendor covers Paystack's fee.
	gone := buy()
	m.a.Call("POST", "/stall-orders/"+gone["id"].(string)+"/refund", m.vendor.Access, map[string]any{"reason": "Out of beef"}).Expect(t, 200, "")
	refunds()
	back := orderOf(m.a.Call("GET", "/stall-orders/"+gone["id"].(string), guest.Access, nil).Expect(t, 200, ""))
	if back["status"] != "refunded" || back["refundReason"] != "Out of beef" || back["code"] != nil {
		t.Fatalf("refunded: %v", back)
	}
	var fee float64
	m.a.Pool.QueryRow(ctx, "SELECT processor_fee_kobo FROM stall_orders WHERE id = $1", gone["id"]).Scan(&fee)
	if got := pending(t, m.a, m.vendor); got != -fee || fee < paystackFee-200 || fee > paystackFee+200 {
		t.Fatalf("vendor after refund: %v, Paystack kept %v", got, fee)
	}

	// The event ends: what was never ready goes back, what was ready stays sold.
	waiting, ready := buy(), buy()
	m.a.Call("POST", "/stall-orders/"+ready["id"].(string)+"/ready", m.vendor.Access, nil).Expect(t, 200, "")
	m.exec(t, "UPDATE event_occurrences SET starts_at = now() - interval '6 hours', ends_at = now() - interval '2 hours' WHERE event_id = $1", m.eventID)
	if _, err := m.a.Vendors.CloseUnserved(ctx); err != nil {
		t.Fatal(err)
	}
	status := func(order map[string]any) any {
		return orderOf(m.a.Call("GET", "/stall-orders/"+order["id"].(string), guest.Access, nil).Expect(t, 200, ""))["status"]
	}
	if status(waiting) != "refund_due" || status(ready) != "ready" {
		t.Fatalf("after the event: waiting %v, ready %v", status(waiting), status(ready))
	}

	// Called off instead: even ready orders go back, and the organiser covers it.
	m.exec(t, "UPDATE events SET status = 'cancelled' WHERE id = $1", m.eventID)
	refunds()
	vendorBefore, hostBefore := pending(t, m.a, m.vendor), pending(t, m.a, m.host)
	if _, err := m.a.Vendors.CloseUnserved(ctx); err != nil {
		t.Fatal(err)
	}
	refunds()
	if status(ready) != "refunded" {
		t.Fatalf("called off: %v", status(ready))
	}
	if v, h := pending(t, m.a, m.vendor), pending(t, m.a, m.host); v != vendorBefore-300000 || h >= hostBefore {
		t.Fatalf("called off: vendor %v → %v, host %v → %v", vendorBefore, v, hostBefore, h)
	}
	// The books balance: nothing in this event's orders was made or lost.
	var drift int64
	m.a.Pool.QueryRow(ctx, `SELECT COALESCE(sum(CASE WHEN to_account = 'outside' THEN -amount_kobo WHEN from_account = 'outside' THEN amount_kobo ELSE 0 END), 0)
		- COALESCE((SELECT sum(amount_kobo) FROM stall_orders WHERE event_id = $1 AND paid_at IS NOT NULL AND status NOT IN ('refunded')), 0)
		FROM ledger_entries WHERE stall_order_id IN (SELECT id FROM stall_orders WHERE event_id = $1)`, m.eventID).Scan(&drift)
	if drift != 0 {
		t.Fatalf("the ledger is off by %d", drift)
	}
}

func TestTheSameOrderTwiceIsOneOrder(t *testing.T) {
	m := openMarket(t)
	guest := m.guest(t, "Guest")
	m.start(t)
	m.open(t)
	body := map[string]any{"items": []map[string]any{m.line("Beef suya", 0, 1)}, "itemsKobo": 300000}
	first := orderOf(m.a.CallWith("POST", "/stalls/"+m.stallID+"/orders", guest.Access, body, map[string]string{"Idempotency-Key": "app-order-key-1"}).Expect(t, 201, ""))
	again := orderOf(m.a.CallWith("POST", "/stalls/"+m.stallID+"/orders", guest.Access, body, map[string]string{"Idempotency-Key": "app-order-key-1"}).Expect(t, 201, ""))
	if first["id"] != again["id"] {
		t.Fatalf("two orders: %v and %v", first["id"], again["id"])
	}
	// The vendor can't buy from themselves, and nobody hoards unpaid orders.
	m.order(guest, 300000, m.line("Beef suya", 0, 1)).Expect(t, 201, "")
	m.order(guest, 300000, m.line("Beef suya", 0, 1)).Expect(t, 201, "")
	m.order(guest, 300000, m.line("Beef suya", 0, 1)).Expect(t, 409, "FINISH_PAYING")
}

// saveCard puts a card on someone's account the way paying does.
func (m market) saveCard(t *testing.T, who testapp.SignedIn) string {
	t.Helper()
	made := orderOf(m.order(who, 300000, m.line("Beef suya", 0, 1)).Expect(t, 201, ""))
	picked := orderOf(m.a.Call("POST", "/stall-orders/"+made["id"].(string)+"/pay", who.Access, map[string]any{"payWith": map[string]any{"method": "card", "saveCard": true}}).Expect(t, 200, ""))
	reference := picked["payment"].(map[string]any)["reference"].(string)
	if picked["id"] == made["id"] || m.a.Paystack.ChannelsFor(reference)[0] != "card" {
		t.Fatalf("picking a card: %v", picked)
	}
	m.a.Paystack.PayByCard(reference, map[string]any{"authorization_code": "AUTH_" + who.UserID, "signature": "SIG_" + who.UserID, "channel": "card",
		"reusable": true, "brand": "visa", "last4": "4081", "exp_month": "12", "exp_year": "2031"})
	m.a.Call("POST", "/stall-orders/"+picked["id"].(string)+"/verify", who.Access, nil).Expect(t, 200, "")
	return m.a.Call("GET", "/me/payment-options", who.Access, nil).Expect(t, 200, "").Data["cards"].([]any)[0].(map[string]any)["id"].(string)
}

func TestPayingForAnOrderAnotherWay(t *testing.T) {
	m := openMarket(t)
	guest := m.guest(t, "Guest")
	m.start(t)
	m.open(t)
	cardID := m.saveCard(t, guest)
	card := func(order map[string]any) map[string]any {
		return map[string]any{"payWith": map[string]any{"cardId": cardID, "amountKobo": order["amountKobo"]}}
	}

	// One tap, with the stock held only once.
	made := orderOf(m.order(guest, 1000000, m.line("Logo tee", 0, 1)).Expect(t, 201, ""))
	paid := orderOf(m.a.Call("POST", "/stall-orders/"+made["id"].(string)+"/pay", guest.Access, card(made)).Expect(t, 200, ""))
	if paid["status"] != "ready" || paid["code"] == nil || m.stock(t) != 1 {
		t.Fatalf("paid: %v, %v left", paid, m.stock(t))
	}
	// The old order's page was still open and gets paid too: that money goes back.
	if late := m.pay(t, guest, made); late["status"] == "ready" && m.stock(t) != 0 {
		t.Fatalf("paid twice: %v, %v left", late, m.stock(t))
	}

	// Declined: the order is still there to pay another way.
	wine := orderOf(m.order(guest, 200000, m.line("Palm wine", 0, 1)).Expect(t, 201, ""))
	m.a.Paystack.ChargeAnswer = "failed"
	declined := m.a.Call("POST", "/stall-orders/"+wine["id"].(string)+"/pay", guest.Access, card(wine)).Expect(t, 402, "CARD_DECLINED")
	held := declined.Details["orderId"].(string)
	m.a.Call("POST", "/stall-orders/"+wine["id"].(string)+"/pay", guest.Access, card(wine)).Expect(t, 409, "WRONG_STAGE")
	m.a.Paystack.ChargeAnswer = ""
	if again := orderOf(m.a.Call("POST", "/stall-orders/"+held+"/pay", guest.Access, card(wine)).Expect(t, 200, "")); again["status"] != "paid" {
		t.Fatalf("after a decline: %v", again)
	}

	// No answer: pressing pay again must not charge again.
	beer := orderOf(m.order(guest, 200000, m.line("Palm wine", 0, 1)).Expect(t, 201, ""))
	m.a.Paystack.ChargeAnswer = "silence"
	waiting := orderOf(m.a.Call("POST", "/stall-orders/"+beer["id"].(string)+"/pay", guest.Access, card(beer)).Expect(t, 200, ""))
	charges := m.a.Paystack.Charges
	m.a.Call("POST", "/stall-orders/"+waiting["id"].(string)+"/pay", guest.Access, card(beer)).Expect(t, 200, "")
	if waiting["status"] != "pending" || m.a.Paystack.Charges != charges {
		t.Fatalf("charged again while waiting: %v", waiting)
	}
	if found := orderOf(m.a.Call("POST", "/stall-orders/"+waiting["id"].(string)+"/verify", guest.Access, nil).Expect(t, 200, "")); found["status"] != "paid" {
		t.Fatalf("after checking: %v", found)
	}
}

func TestPayingAStallFeeWithASavedCard(t *testing.T) {
	m := openMarket(t)
	m.start(t)
	m.open(t)
	ada := m.guest(t, "Ada Two")
	cardID := m.saveCard(t, ada)
	vendorID := becomeVendor(t, m.a, ada, "Second Kitchen")
	eventID := publish(t, m.a, m.host)
	typeID := plan(t, m.a, m.host, eventID, false, map[string]any{"name": "Food stall", "category": "food", "feeKobo": 1000000, "quantity": 1})["types"].([]any)[0].(map[string]any)["id"]
	id := "/stalls/" + stall(m.a.Call("POST", "/events/"+eventID+"/stalls", m.host.Access, map[string]any{"vendorId": vendorID, "stallTypeId": typeID}).Expect(t, 201, ""))["id"].(string)
	m.a.Call("POST", id+"/accept", ada.Access, nil).Expect(t, 200, "")
	// Starts with a transfer, then changes their mind: the only stall is still theirs to pay for.
	m.a.Call("POST", id+"/pay", ada.Access, map[string]any{"payWith": map[string]any{"method": "transfer"}}).Expect(t, 200, "")
	paid := stall(m.a.Call("POST", id+"/pay", ada.Access, map[string]any{"payWith": map[string]any{"cardId": cardID, "amountKobo": 1060000}}).Expect(t, 200, ""))
	if paid["status"] != "confirmed" || pending(t, m.a, m.host) != 1000000 {
		t.Fatalf("stall fee: %v", paid)
	}
}
