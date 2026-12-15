//go:build integration

package together_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/testapp"
	"github.com/use-vera/backend/internal/together"
)

const price = 500000 // ₦5,000 a ticket

type event struct{ id, dateID, tierID string }

func hostEvent(t *testing.T, a *testapp.App, host testapp.SignedIn, priceKobo int) event {
	t.Helper()
	start := time.Now().Add(10 * 24 * time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Together Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(4 * time.Hour).UTC().Format(time.RFC3339),
		"tiers": []map[string]any{{"name": "Regular", "priceKobo": priceKobo, "quantity": 50}}, "publish": true,
	}).Expect(t, 201, "")
	return event{
		id:     created.Data["event"].(map[string]any)["id"].(string),
		dateID: created.Data["date"].(map[string]any)["id"].(string),
		tierID: created.Data["tiers"].([]any)[0].(map[string]any)["id"].(string),
	}
}

// buy gets someone tickets, paying through the fake Paystack when they cost.
func buy(t *testing.T, a *testapp.App, e event, who testapp.SignedIn, quantity int) []string {
	t.Helper()
	started := a.Call("POST", "/events/"+e.id+"/checkout", who.Access, map[string]any{
		"dateId": e.dateID, "tierId": e.tierID, "quantity": quantity, "returnUrl": "vera://checkout/done",
	}).Expect(t, 201, "")
	order := started.Data["order"].(map[string]any)
	if order["status"] == "pending" {
		a.Paystack.Pay(order["payment"].(map[string]any)["reference"].(string))
		order = a.Call("POST", "/orders/"+order["id"].(string)+"/verify", who.Access, nil).Expect(t, 200, "").Data["order"].(map[string]any)
	}
	var ids []string
	for _, id := range order["ticketIds"].([]any) {
		ids = append(ids, id.(string))
	}
	return ids
}

func group(r testapp.Response) map[string]any { return r.Data["group"].(map[string]any) }

func available(t *testing.T, a *testapp.App, who testapp.SignedIn) float64 {
	t.Helper()
	return a.Call("GET", "/me/wallet", who.Access, nil).Expect(t, 200, "").Data["availableKobo"].(float64)
}

func pending(t *testing.T, a *testapp.App, who testapp.SignedIn) float64 {
	t.Helper()
	return a.Call("GET", "/me/wallet", who.Access, nil).Expect(t, 200, "").Data["pendingKobo"].(float64)
}

func inboxKinds(t *testing.T, a *testapp.App, who testapp.SignedIn) map[string]int {
	t.Helper()
	kinds := map[string]int{}
	for _, item := range a.Call("GET", "/me/notifications", who.Access, nil).Expect(t, 200, "").Data["items"].([]any) {
		kinds[item.(map[string]any)["kind"].(string)]++
	}
	return kinds
}

// setUp makes a group with the owner holding two paid tickets and a
// friend who has joined.
func setUp(t *testing.T, a *testapp.App, priceKobo int) (owner, friend testapp.SignedIn, e event, groupID string, tickets []string) {
	t.Helper()
	host := a.SignUp("Host")
	owner = a.SignUp("Owner Person")
	friend = a.SignUp("Friend Person")
	e = hostEvent(t, a, host, priceKobo)
	tickets = buy(t, a, e, owner, 2)
	groupID = group(a.Call("POST", "/together", owner.Access, map[string]any{"dateId": e.dateID}).Expect(t, 200, ""))["id"].(string)
	a.Call("POST", "/together/"+groupID+"/invites", owner.Access, map[string]any{"userIds": []string{friend.UserID}}).Expect(t, 200, "")
	a.Call("POST", "/together/"+groupID+"/respond", friend.Access, map[string]any{"accept": true}).Expect(t, 200, "")
	return owner, friend, e, groupID, tickets
}

func shares(g map[string]any) []map[string]any {
	out := []map[string]any{}
	for _, s := range g["shares"].([]any) {
		out = append(out, s.(map[string]any))
	}
	return out
}

// acceptOffer accepts the newest ticket offered to someone.
func acceptOffer(t *testing.T, a *testapp.App, who testapp.SignedIn) {
	t.Helper()
	offers := a.Call("GET", "/me/transfers", who.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	for _, offer := range offers {
		if o := offer.(map[string]any); o["incoming"] == true { // the list holds open offers only
			a.Call("POST", "/transfers/"+o["id"].(string)+"/accept", who.Access, nil).Expect(t, 200, "")
			return
		}
	}
	t.Fatalf("no offer to accept: %v", offers)
}

func TestPaybackFeeLeavesTheFullPrice(t *testing.T) {
	for _, amount := range []int64{100000, 249000, 250000, price, 13000000, 50000000} {
		fee := together.PaybackFee(amount)
		if got := amount + fee - paystack.EstimateFee(amount+fee); got != amount {
			t.Errorf("₦%d: total %d leaves %d after Paystack", amount/100, amount+fee, got)
		}
	}
	if together.PaybackFee(0) != 0 {
		t.Error("a free ticket has no fee")
	}
}

func TestAGroupInvitesAndItsChat(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	owner := a.SignUp("Owner Person")
	friend := a.SignUp("Friend")
	blocked := a.SignUp("Blocked")
	stranger := a.SignUp("Stranger")
	e := hostEvent(t, a, host, price)

	created := group(a.Call("POST", "/together", owner.Access, map[string]any{"dateId": e.dateID}).Expect(t, 200, ""))
	if again := group(a.Call("POST", "/together", owner.Access, map[string]any{"dateId": e.dateID}).Expect(t, 200, "")); again["id"] != created["id"] {
		t.Fatal("opening twice made two groups")
	}
	id := created["id"].(string)
	if created["isOwner"] != true || created["myStatus"] != "joined" || created["open"] != true {
		t.Fatalf("group: %v", created)
	}

	a.Call("POST", "/people/"+owner.UserID+"/block", blocked.Access, nil).Expect(t, 200, "")
	invited := a.Call("POST", "/together/"+id+"/invites", owner.Access, map[string]any{"userIds": []string{friend.UserID, blocked.UserID, owner.UserID}}).Expect(t, 200, "")
	if got := invited.Data["invited"].([]any); len(got) != 1 || got[0] != friend.UserID {
		t.Fatalf("invited: %v", got)
	}
	if inboxKinds(t, a, friend)["together_invite"] != 1 || len(inboxKinds(t, a, blocked)) != 0 {
		t.Fatal("the invite went to the wrong people")
	}

	// The friend sees the group to answer; a stranger doesn't.
	if g := group(a.Call("GET", "/together/"+id, friend.Access, nil).Expect(t, 200, "")); g["myStatus"] != "invited" {
		t.Fatalf("friend's view: %v", g)
	}
	a.Call("GET", "/together/"+id, stranger.Access, nil).Expect(t, 404, "GROUP_NOT_FOUND")
	a.Call("POST", "/together/"+id+"/invites", friend.Access, map[string]any{"userIds": []string{stranger.UserID}}).Expect(t, 404, "GROUP_NOT_FOUND")
	a.Call("POST", "/together/"+id+"/respond", stranger.Access, map[string]any{"accept": true}).Expect(t, 409, "NO_INVITE")
	a.Call("GET", "/conversations/"+created["conversationId"].(string), friend.Access, nil).Expect(t, 404, "CONVERSATION_NOT_FOUND")

	// Reminding an invite works once a day.
	a.Call("POST", "/together/"+id+"/members/"+friend.UserID+"/remind", owner.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/together/"+id+"/members/"+friend.UserID+"/remind", owner.Access, nil).Expect(t, 429, "REMIND_LIMIT")

	a.Call("POST", "/together/"+id+"/respond", friend.Access, map[string]any{"accept": true}).Expect(t, 200, "")
	if inboxKinds(t, a, owner)["together_joined"] != 1 {
		t.Fatal("the owner wasn't told the friend joined")
	}
	// Joining puts the friend in the group's chat.
	a.Call("POST", "/conversations/"+created["conversationId"].(string)+"/messages", friend.Access, map[string]any{"body": "Can't wait"}).Expect(t, 201, "")
	mine := a.Call("GET", "/together?dateId="+e.dateID, friend.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(mine) != 1 || mine[0].(map[string]any)["joinedCount"] != float64(2) {
		t.Fatalf("friend's groups: %v", mine)
	}

	// The owner can't leave; the friend can, and leaves the chat too.
	a.Call("POST", "/together/"+id+"/leave", owner.Access, nil).Expect(t, 404, "GROUP_NOT_FOUND")
	a.Call("POST", "/together/"+id+"/leave", friend.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/conversations/"+created["conversationId"].(string)+"/messages", friend.Access, map[string]any{"body": "bye"}).Expect(t, 404, "CONVERSATION_NOT_FOUND")

	// 12 to a group.
	var many []string
	for range together.GroupSize {
		many = append(many, a.SignUp("Crowd").UserID)
	}
	a.Call("POST", "/together/"+id+"/invites", owner.Access, map[string]any{"userIds": many[:11]}).Expect(t, 200, "")
	a.Call("POST", "/together/"+id+"/invites", owner.Access, map[string]any{"userIds": many[11:]}).Expect(t, 409, "GROUP_FULL")
}

func TestAFriendPaysTheOwnerBack(t *testing.T) {
	a := testapp.New(t)
	owner, friend, _, id, tickets := setUp(t, a, price)
	stranger := a.SignUp("Stranger")
	before := available(t, a, owner)

	sent := group(a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[0], "userId": friend.UserID}).Expect(t, 201, ""))
	share := shares(sent)[0]
	fee := together.PaybackFee(price)
	if share["status"] != "open" || share["amountKobo"] != float64(price) || share["feeKobo"] != float64(fee) || share["totalKobo"] != float64(price+fee) {
		t.Fatalf("share: %v", share)
	}
	shareID := share["id"].(string)

	a.Call("POST", "/together/shares/"+shareID+"/pay", friend.Access, map[string]any{}).Expect(t, 409, "TICKET_NOT_ACCEPTED")
	acceptOffer(t, a, friend)
	a.Call("POST", "/together/shares/"+shareID+"/pay", owner.Access, map[string]any{}).Expect(t, 404, "SHARE_NOT_FOUND")
	a.Call("POST", "/together/shares/"+shareID+"/pay", stranger.Access, map[string]any{}).Expect(t, 404, "SHARE_NOT_FOUND")
	a.Call("POST", "/together/shares/"+shareID+"/pay", friend.Access, map[string]any{"returnUrl": "https://evil.example"}).Expect(t, 400, "VALIDATION_FAILED")

	payment := a.Call("POST", "/together/shares/"+shareID+"/pay", friend.Access, map[string]any{}).Expect(t, 200, "").Data["payment"].(map[string]any)
	again := a.Call("POST", "/together/shares/"+shareID+"/pay", friend.Access, map[string]any{}).Expect(t, 200, "").Data["payment"].(map[string]any)
	reference := payment["reference"].(string)
	if payment["totalKobo"] != float64(price+fee) || again["reference"] != reference || reference[:4] != together.ReferencePrefix {
		t.Fatalf("payment: %v / %v", payment, again)
	}

	beforePending := pending(t, a, owner)
	// Asking before paying changes nothing.
	a.Call("POST", "/together/shares/"+shareID+"/verify", friend.Access, nil).Expect(t, 200, "")
	if available(t, a, owner) != before {
		t.Fatal("money arrived before anyone paid")
	}

	a.Paystack.Pay(reference)
	paid := shares(group(a.Call("POST", "/together/shares/"+shareID+"/verify", friend.Access, nil).Expect(t, 200, "")))[0]
	if paid["status"] != "paid" {
		t.Fatalf("after paying: %v", paid)
	}
	// It waits like a sale: pending until the date has been over a while.
	if got, held := available(t, a, owner), pending(t, a, owner); got != before || held != beforePending+price {
		t.Fatalf("owner's available %v (want %v), pending %v (want %v)", got, before, held, beforePending+price)
	}
	if inboxKinds(t, a, owner)["together_paid"] != 1 {
		t.Fatal("the owner wasn't told")
	}

	// The webhook arriving as well pays nothing twice.
	body, signature := a.Paystack.Webhook(reference)
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": signature}).Expect(t, 200, "")
	if got := pending(t, a, owner); got != beforePending+price {
		t.Fatalf("a repeated confirmation paid again: %v", got)
	}
	a.Call("POST", "/together/shares/"+shareID+"/pay", friend.Access, map[string]any{}).Expect(t, 409, "ALREADY_PAID")

	// Every movement balances: what came in equals what went out.
	var in, out int64
	a.Pool.QueryRow(context.Background(), `SELECT
		COALESCE(sum(amount_kobo) FILTER (WHERE from_account = 'outside'), 0),
		COALESCE(sum(amount_kobo) FILTER (WHERE to_account IN ('pending', 'vera')) , 0) - COALESCE(sum(amount_kobo) FILTER (WHERE from_account = 'vera'), 0)
		+ COALESCE(sum(amount_kobo) FILTER (WHERE to_account = 'paystack_fees'), 0)
		FROM ledger_entries WHERE together_share_id = $1`, shareID).Scan(&in, &out)
	if in != price+fee || out != in {
		t.Fatalf("ledger: in %d, accounted %d, want %d", in, out, price+fee)
	}

	// Once the date has been over a while, the payback can be withdrawn.
	if _, err := a.Pool.Exec(context.Background(),
		"UPDATE event_occurrences SET starts_at = now() - interval '3 hours', ends_at = now() - interval '1 hour' WHERE id = (SELECT date_id FROM together_groups WHERE id = $1)", id); err != nil {
		t.Fatal(err)
	}
	if settled, err := a.Together.SettlePaybacks(context.Background()); err != nil || settled < 1 {
		t.Fatalf("settled %d (%v)", settled, err)
	}
	if got, held := available(t, a, owner), pending(t, a, owner); got != before+price || held != beforePending {
		t.Fatalf("after settling: available %v (want %v), pending %v (want %v)", got, before+price, held, beforePending)
	}
}

func TestSharesThatArentOwed(t *testing.T) {
	a := testapp.New(t)
	owner, friend, e, id, tickets := setUp(t, a, price)
	outsider := a.SignUp("Outsider")

	// Only the owner sends, only their own tickets, only to people who joined.
	a.Call("POST", "/together/"+id+"/tickets", friend.Access, map[string]any{"ticketId": tickets[0], "userId": owner.UserID}).Expect(t, 403, "OWNER_ONLY")
	a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[0], "userId": outsider.UserID}).Expect(t, 409, "NOT_A_MEMBER")
	otherTickets := buy(t, a, e, outsider, 1)
	a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": otherTickets[0], "userId": friend.UserID}).Expect(t, 409, "TICKET_NOT_SENDABLE")

	// On me from the start.
	treated := shares(group(a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[0], "userId": friend.UserID, "onMe": true}).Expect(t, 201, "")))[0]
	if treated["status"] != "on_me" || treated["feeKobo"] != float64(0) {
		t.Fatalf("on me: %v", treated)
	}
	acceptOffer(t, a, friend)
	a.Call("POST", "/together/shares/"+treated["id"].(string)+"/pay", friend.Access, map[string]any{}).Expect(t, 409, "SHARE_NOT_OPEN")

	// Owed, then nudged once a day, then waived.
	owed := shares(group(a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[1], "userId": friend.UserID}).Expect(t, 201, "")))[1]
	shareID := owed["id"].(string)
	a.Call("POST", "/together/shares/"+shareID+"/nudge", friend.Access, nil).Expect(t, 409, "SHARE_NOT_OPEN")
	a.Call("POST", "/together/shares/"+shareID+"/nudge", owner.Access, nil).Expect(t, 200, "")
	a.Call("POST", "/together/shares/"+shareID+"/nudge", owner.Access, nil).Expect(t, 429, "NUDGE_LIMIT")
	if inboxKinds(t, a, friend)["together_nudge"] != 1 {
		t.Fatal("the friend wasn't nudged")
	}
	a.Call("POST", "/together/shares/"+shareID+"/on-me", friend.Access, nil).Expect(t, 409, "SHARE_NOT_OPEN")
	a.Call("POST", "/together/shares/"+shareID+"/on-me", owner.Access, nil).Expect(t, 200, "")

	// A friend sees only their own shares; the owner sees all.
	if mine := shares(group(a.Call("GET", "/together/"+id, friend.Access, nil).Expect(t, 200, ""))); len(mine) != 2 {
		t.Fatalf("friend's shares: %v", mine)
	}
}

func TestAFreeTicketIsAlwaysOnTheOwner(t *testing.T) {
	a := testapp.New(t)
	owner, friend, _, id, tickets := setUp(t, a, 0)
	share := shares(group(a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[0], "userId": friend.UserID}).Expect(t, 201, "")))[0]
	if share["status"] != "on_me" || share["amountKobo"] != float64(0) {
		t.Fatalf("free ticket share: %v", share)
	}
}

func TestACalledOffDateRefundsPaybacks(t *testing.T) {
	a := testapp.New(t)
	owner, friend, e, id, tickets := setUp(t, a, price)
	paidID := shares(group(a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[0], "userId": friend.UserID}).Expect(t, 201, "")))[0]["id"].(string)
	acceptOffer(t, a, friend)
	reference := a.Call("POST", "/together/shares/"+paidID+"/pay", friend.Access, map[string]any{}).Expect(t, 200, "").Data["payment"].(map[string]any)["reference"].(string)
	a.Paystack.Pay(reference)
	a.Call("POST", "/together/shares/"+paidID+"/verify", friend.Access, nil).Expect(t, 200, "")
	other := a.SignUp("Other")
	a.Call("POST", "/together/"+id+"/invites", owner.Access, map[string]any{"userIds": []string{other.UserID}}).Expect(t, 200, "")
	a.Call("POST", "/together/"+id+"/respond", other.Access, map[string]any{"accept": true}).Expect(t, 200, "")
	openID := shares(group(a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[1], "userId": other.UserID}).Expect(t, 201, "")))[1]["id"].(string)
	before := pending(t, a, owner)

	a.Pool.Exec(context.Background(), "UPDATE event_occurrences SET status = 'cancelled', cancelled_at = now() WHERE id = $1", e.dateID)
	if _, err := a.Together.SendRefunds(context.Background()); err != nil {
		t.Fatal(err)
	}
	fee := together.PaybackFee(price)
	if got := a.Paystack.RefundedFor(reference); got != int64(price+fee) {
		t.Fatalf("refunded %d, want the friend's whole payment %d", got, price+fee)
	}
	// The payback hadn't settled, so it comes back out of pending.
	if got := pending(t, a, owner); got != before-price {
		t.Fatalf("owner's pending %v, want %v", got, before-price)
	}
	var paidStatus, openStatus string
	a.Pool.QueryRow(context.Background(), "SELECT status FROM together_shares WHERE id = $1", paidID).Scan(&paidStatus)
	a.Pool.QueryRow(context.Background(), "SELECT status FROM together_shares WHERE id = $1", openID).Scan(&openStatus)
	if paidStatus != "refunded" || openStatus != "cancelled" {
		t.Fatalf("after calling it off: paid share %s, open share %s", paidStatus, openStatus)
	}
	// Running again refunds nothing twice.
	a.Together.SendRefunds(context.Background())
	if got := a.Paystack.RefundedFor(reference); got != int64(price+fee) {
		t.Fatalf("refunded twice: %d", got)
	}
}

func TestAPaymentThatCantCountIsGivenBack(t *testing.T) {
	a := testapp.New(t)
	owner, friend, _, id, tickets := setUp(t, a, price)
	shareID := shares(group(a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[0], "userId": friend.UserID}).Expect(t, 201, "")))[0]["id"].(string)
	acceptOffer(t, a, friend)
	reference := a.Call("POST", "/together/shares/"+shareID+"/pay", friend.Access, map[string]any{}).Expect(t, 200, "").Data["payment"].(map[string]any)["reference"].(string)
	before := available(t, a, owner)

	// The owner lets them off while they're paying; the payment still lands.
	a.Call("POST", "/together/shares/"+shareID+"/on-me", owner.Access, nil).Expect(t, 200, "")
	a.Paystack.Pay(reference)
	body, signature := a.Paystack.Webhook(reference)
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": signature}).Expect(t, 200, "")
	if available(t, a, owner) != before {
		t.Fatal("a payment for a waived share reached the owner")
	}
	a.Together.SendRefunds(context.Background())
	fee := together.PaybackFee(price)
	if got := a.Paystack.RefundedFor(reference); got != int64(price+fee) {
		t.Fatalf("refunded %d, want %d", got, price+fee)
	}
}

// Reads take 3 queries or fewer, writes 8 or fewer (README, rule 2).
func TestTogetherStaysWithinTheQueryBudget(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	owner := a.SignUp("Owner")
	friend := a.SignUp("Friend")
	e := hostEvent(t, a, host, price)
	tickets := buy(t, a, e, owner, 1)
	c := a.Call("POST", "/together", owner.Access, map[string]any{"dateId": e.dateID})
	id := group(c)["id"].(string)
	i := a.Call("POST", "/together/"+id+"/invites", owner.Access, map[string]any{"userIds": []string{friend.UserID}})
	r := a.Call("POST", "/together/"+id+"/respond", friend.Access, map[string]any{"accept": true})
	g := a.Call("GET", "/together/"+id, owner.Access, nil)
	s := a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[0], "userId": friend.UserID})
	shareID := shares(group(s))[0]["id"].(string)
	acceptOffer(t, a, friend)
	p := a.Call("POST", "/together/shares/"+shareID+"/pay", friend.Access, map[string]any{})
	a.Paystack.Pay(p.Data["payment"].(map[string]any)["reference"].(string))
	v := a.Call("POST", "/together/shares/"+shareID+"/verify", friend.Access, nil)
	for name, got := range map[string]int{"create": c.Queries, "invite": i.Queries, "respond": r.Queries, "send": s.Queries, "pay": p.Queries, "verify": v.Queries} {
		if got > 8 {
			t.Errorf("%s took %d queries", name, got)
		}
	}
	if g.Queries > 3 {
		t.Errorf("viewing a group took %d queries", g.Queries)
	}
}

func TestPayingBackWithASavedCard(t *testing.T) {
	a := testapp.New(t)
	owner, friend, _, id, tickets := setUp(t, a, price)
	sent := group(a.Call("POST", "/together/"+id+"/tickets", owner.Access, map[string]any{"ticketId": tickets[0], "userId": friend.UserID}).Expect(t, 201, ""))
	path := "/together/shares/" + shares(sent)[0]["id"].(string)
	acceptOffer(t, a, friend)
	card := a.SaveCard(friend)
	pay := func() testapp.Response {
		return a.Call("POST", path+"/pay", friend.Access, map[string]any{"payWith": map[string]any{"cardId": card, "amountKobo": price + together.PaybackFee(price)}})
	}
	// Declined: they can try again.
	a.Paystack.ChargeAnswer = "failed"
	pay().Expect(t, 402, "CARD_DECLINED")
	a.Paystack.ChargeAnswer = ""

	// Four taps at once: one charge.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); pay() }()
	}
	wg.Wait()
	if a.Paystack.Charges != 1 {
		t.Fatalf("charged %d times", a.Paystack.Charges)
	}
	if paid := shares(group(a.Call("POST", path+"/verify", friend.Access, nil).Expect(t, 200, "")))[0]; paid["status"] != "paid" {
		t.Fatalf("share: %v", paid)
	}
}
