//go:build integration

package wallet_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/testapp"
	"github.com/use-vera/backend/internal/wallet"
)

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

type event struct{ id, dateID, tierID string }

// sellOut publishes a paid event and sells quantity tickets at price, paid
// through (fake) Paystack.
func sellOut(t *testing.T, a *testapp.App, host, fan testapp.SignedIn, priceKobo int64, quantity int, feeMode string) (event, string) {
	t.Helper()
	start := time.Now().Add(10 * 24 * time.Hour)
	created := a.Call("POST", "/events", host.Access, map[string]any{
		"name": "Money Night", "address": "1 Test Street", "city": "Lagos", "latitude": 6.45, "longitude": 3.39,
		"startsAt": iso(start), "endsAt": iso(start.Add(4 * time.Hour)), "publish": true, "feeMode": feeMode,
		"tiers": []map[string]any{{"name": "Regular", "priceKobo": priceKobo, "quantity": 100}},
	}).Expect(t, 201, "")
	e := event{
		id:     created.Data["event"].(map[string]any)["id"].(string),
		dateID: created.Data["date"].(map[string]any)["id"].(string),
		tierID: created.Data["tiers"].([]any)[0].(map[string]any)["id"].(string),
	}
	return e, buy(t, a, fan, e, quantity)
}

func buy(t *testing.T, a *testapp.App, fan testapp.SignedIn, e event, quantity int) string {
	t.Helper()
	o := a.Call("POST", "/events/"+e.id+"/checkout", fan.Access, map[string]any{"dateId": e.dateID, "tierId": e.tierID, "quantity": quantity}).
		Expect(t, 201, "").Data["order"].(map[string]any)
	if o["payment"] == nil {
		return o["id"].(string) // free: issued at once
	}
	a.Paystack.Pay(o["payment"].(map[string]any)["reference"].(string))
	a.Call("POST", "/orders/"+o["id"].(string)+"/verify", fan.Access, nil).Expect(t, 200, "")
	return o["id"].(string)
}

func balances(t *testing.T, a *testapp.App, who testapp.SignedIn) (pending, available, inFlight float64) {
	t.Helper()
	w := a.Call("GET", "/me/wallet", who.Access, nil).Expect(t, 200, "").Data
	return w["pendingKobo"].(float64), w["availableKobo"].(float64), w["inFlightKobo"].(float64)
}

// endDate moves a date into the past, as if it happened.
func endDate(t *testing.T, a *testapp.App, dateID string, ago time.Duration) {
	t.Helper()
	ends := time.Now().Add(-ago)
	if _, err := a.Pool.Exec(context.Background(), "UPDATE event_occurrences SET starts_at = $2, ends_at = $3 WHERE id = $1",
		dateID, ends.Add(-4*time.Hour), ends); err != nil {
		t.Fatal(err)
	}
}

// setPayoutAccount saves the fake bank account and opens withdrawals at once.
func setPayoutAccount(t *testing.T, a *testapp.App, who testapp.SignedIn) {
	t.Helper()
	a.Call("POST", "/me/payout-account/code", who.Access, nil).Expect(t, 200, "")
	a.Call("PUT", "/me/payout-account", who.Access, map[string]any{
		"bankCode": "058", "accountNumber": testapp.FakeAccountNumber, "code": a.Outbox.Code(t, who.Email),
	}).Expect(t, 200, "")
	if _, err := a.Pool.Exec(context.Background(), "UPDATE payout_accounts SET changed_at = now() - interval '25 hours' WHERE user_id = $1", who.UserID); err != nil {
		t.Fatal(err)
	}
}

// veraKept is Vera's revenue from the ledger: fees in, minus fees out and
// Paystack's charges.
func veraKept(t *testing.T, a *testapp.App, eventID string) int64 {
	t.Helper()
	var kept int64
	err := a.Pool.QueryRow(context.Background(), `
		SELECT COALESCE(sum(CASE WHEN to_account = 'vera' THEN amount_kobo ELSE -amount_kobo END), 0)
		FROM ledger_entries WHERE event_id = $1 AND (to_account = 'vera' OR from_account = 'vera')`, eventID).Scan(&kept)
	if err != nil {
		t.Fatal(err)
	}
	return kept
}

func TestSalesSettleIntoTheWallet(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")

	// ₦5,000 tickets, fee absorbed: Vera's fee is 5% + ₦100 = ₦350 a ticket;
	// the organizer's share is ₦4,650 a ticket. Paystack keeps 1.5% + ₦100
	// of the ₦10,000 payment: ₦250, out of Vera's fee.
	e, _ := sellOut(t, a, host, fan, 500000, 2, "absorbed")
	if pending, available, _ := balances(t, a, host); pending != 930000 || available != 0 {
		t.Fatalf("after the sale: pending %v, available %v", pending, available)
	}
	if kept := veraKept(t, a, e.id); kept != 70000-25000 {
		t.Fatalf("Vera kept %d kobo", kept)
	}
	w := a.Call("GET", "/me/wallet", host.Access, nil).Expect(t, 200, "").Data
	if dates := w["pending"].([]any); len(dates) != 1 || dates[0].(map[string]any)["amountKobo"] != float64(930000) {
		t.Fatalf("pending by date: %v", w["pending"])
	}
	// The buyer has nothing in their wallet.
	if pending, available, _ := balances(t, a, fan); pending != 0 || available != 0 {
		t.Fatalf("buyer's wallet: %v %v", pending, available)
	}

	// Not yet: the date isn't over. (Settle runs over the whole test
	// database, so judge by this host's balance, not the count.)
	if _, err := a.Wallet.Settle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if pending, available, _ := balances(t, a, host); pending != 930000 || available != 0 {
		t.Fatalf("settled before the date: pending %v, available %v", pending, available)
	}
	// Over, but only just: still waiting.
	endDate(t, a, e.dateID, time.Hour)
	a.Wallet.Settle(context.Background())
	if pending, _, _ := balances(t, a, host); pending != 930000 {
		t.Fatalf("settled too soon: %v pending", pending)
	}
	// A day after it ended, the money is the organizer's to take, once.
	endDate(t, a, e.dateID, 25*time.Hour)
	if settled, err := a.Wallet.Settle(context.Background()); err != nil || settled < 1 {
		t.Fatalf("settled %d (%v)", settled, err)
	}
	a.Wallet.Settle(context.Background())
	if pending, available, _ := balances(t, a, host); pending != 0 || available != 930000 {
		t.Fatalf("after settling: pending %v, available %v", pending, available)
	}

	activity := a.Call("GET", "/me/wallet/activity?limit=1", host.Access, nil).Expect(t, 200, "").Data
	first := activity["items"].([]any)[0].(map[string]any)
	if first["kind"] != "settlement" || first["direction"] != "move" || activity["next"] == "" {
		t.Fatalf("activity: %v", activity)
	}
	rest := a.Call("GET", "/me/wallet/activity?cursor="+activity["next"].(string), host.Access, nil).Expect(t, 200, "").Data
	if sale := rest["items"].([]any)[0].(map[string]any); sale["kind"] != "sale" || sale["direction"] != "in" || sale["amountKobo"] != float64(930000) {
		t.Fatalf("next page: %v", rest)
	}

	// Ledger rows can't be changed or deleted.
	if _, err := a.Pool.Exec(context.Background(), "UPDATE ledger_entries SET amount_kobo = 1 WHERE event_id = $1", e.id); err == nil {
		t.Fatal("a ledger row was changed")
	}
	if _, err := a.Pool.Exec(context.Background(), "DELETE FROM ledger_entries WHERE event_id = $1", e.id); err == nil {
		t.Fatal("a ledger row was deleted")
	}
}

func TestPassedOnFeesAndFreeTickets(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	// The buyer pays ₦5,350; the organizer gets the full ₦5,000.
	sellOut(t, a, host, fan, 500000, 1, "passed_on")
	if pending, _, _ := balances(t, a, host); pending != 500000 {
		t.Fatalf("passed-on fee: pending %v", pending)
	}
	// Free tickets move no money and charge no fee.
	other := a.SignUp("Free Host")
	e, _ := sellOut(t, a, other, fan, 0, 2, "absorbed")
	if pending, available, _ := balances(t, a, other); pending != 0 || available != 0 {
		t.Fatalf("free tickets moved money: %v %v", pending, available)
	}
	var rows int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM ledger_entries WHERE event_id = $1", e.id).Scan(&rows)
	if rows != 0 {
		t.Fatalf("free tickets wrote %d ledger rows", rows)
	}
}

func TestPayoutAccounts(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")

	banks := a.Call("GET", "/banks", host.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	if len(banks) != 2 || banks[0].(map[string]any)["name"] != "Access Bank" {
		t.Fatalf("banks: %v", banks)
	}
	resolved := a.Call("POST", "/me/payout-account/resolve", host.Access, map[string]any{"bankCode": "058", "accountNumber": testapp.FakeAccountNumber}).Expect(t, 200, "")
	if resolved.Data["accountName"] != testapp.FakeAccountName || resolved.Data["bankName"] != "GTBank" {
		t.Fatalf("resolved: %v", resolved.Data)
	}
	a.Call("POST", "/me/payout-account/resolve", host.Access, map[string]any{"bankCode": "058", "accountNumber": "9999999999"}).Expect(t, 400, "ACCOUNT_NOT_FOUND")
	a.Call("POST", "/me/payout-account/resolve", host.Access, map[string]any{"bankCode": "999", "accountNumber": testapp.FakeAccountNumber}).Expect(t, 400, "VALIDATION_FAILED")
	a.Call("POST", "/me/payout-account/resolve", host.Access, map[string]any{"bankCode": "058", "accountNumber": "12345"}).Expect(t, 400, "VALIDATION_FAILED")

	// Saving needs the code from the account's email.
	account := map[string]any{"bankCode": "058", "accountNumber": testapp.FakeAccountNumber, "code": "000000"}
	a.Call("PUT", "/me/payout-account", host.Access, account).Expect(t, 400, "OTP_EXPIRED")
	a.Call("POST", "/me/payout-account/code", host.Access, nil).Expect(t, 200, "")
	a.Call("PUT", "/me/payout-account", host.Access, account).Expect(t, 400, "OTP_INVALID")
	account["code"] = a.Outbox.Code(t, host.Email)
	saved := a.Call("PUT", "/me/payout-account", host.Access, account).Expect(t, 200, "").Data["payoutAccount"].(map[string]any)
	if saved["accountLast4"] != "6789" || saved["accountName"] != testapp.FakeAccountName {
		t.Fatalf("saved: %v", saved)
	}
	if notice := a.Outbox.Last(t, host.Email); notice.Subject != "Your Vera payout account changed" {
		t.Fatalf("no change notice: %q", notice.Subject)
	}
	// The code works once.
	a.Call("PUT", "/me/payout-account", host.Access, account).Expect(t, 400, "OTP_EXPIRED")
	// Vera keeps only the last four digits.
	var stored string
	a.Pool.QueryRow(context.Background(), "SELECT row_to_json(p)::text FROM payout_accounts p WHERE user_id = $1", host.UserID).Scan(&stored)
	if len(stored) == 0 || contains(stored, testapp.FakeAccountNumber) {
		t.Fatalf("the full account number was stored: %s", stored)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestWithdrawals(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e, _ := sellOut(t, a, host, fan, 5000000, 3, "absorbed") // ₦150,000 of tickets
	endDate(t, a, e.dateID, 25*time.Hour)
	a.Wallet.Settle(context.Background())
	_, available, _ := balances(t, a, host)
	// 3 × (₦50,000 − ₦2,600 fee) = ₦142,200.
	if available != 14220000 {
		t.Fatalf("available %v", available)
	}

	// The fee is three times Paystack's charge: ₦50 + ₦50 stamp duty above ₦50,000.
	quote := a.Call("GET", "/me/withdrawals/quote?amountKobo=10000000", host.Access, nil).Expect(t, 200, "").Data
	if quote["feeKobo"] != float64(30000) || quote["sentKobo"] != float64(9970000) {
		t.Fatalf("quote: %v", quote)
	}
	small := a.Call("GET", "/me/withdrawals/quote?amountKobo=300000", host.Access, nil).Expect(t, 200, "").Data
	if small["feeKobo"] != float64(3000) {
		t.Fatalf("₦3,000 withdrawal fee: %v", small)
	}
	a.Call("GET", "/me/withdrawals/quote?amountKobo=5000", host.Access, nil).Expect(t, 400, "VALIDATION_FAILED")

	// No payout account yet.
	a.Call("POST", "/me/withdrawals", host.Access, map[string]any{"amountKobo": 10000000}).Expect(t, 409, "NO_PAYOUT_ACCOUNT")
	// A new account waits a day.
	a.Call("POST", "/me/payout-account/code", host.Access, nil).Expect(t, 200, "")
	a.Call("PUT", "/me/payout-account", host.Access, map[string]any{
		"bankCode": "058", "accountNumber": testapp.FakeAccountNumber, "code": a.Outbox.Code(t, host.Email),
	}).Expect(t, 200, "")
	a.Call("POST", "/me/withdrawals", host.Access, map[string]any{"amountKobo": 10000000}).Expect(t, 409, "PAYOUT_ACCOUNT_NEW")
	a.Pool.Exec(context.Background(), "UPDATE payout_accounts SET changed_at = now() - interval '25 hours' WHERE user_id = $1", host.UserID)

	a.Call("POST", "/me/withdrawals", host.Access, map[string]any{"amountKobo": 99999999}).Expect(t, 409, "NOT_ENOUGH_MONEY")
	key := map[string]string{"Idempotency-Key": "withdraw-test-1"}
	first := a.CallWith("POST", "/me/withdrawals", host.Access, map[string]any{"amountKobo": 10000000}, key).Expect(t, 201, "").Data["withdrawal"].(map[string]any)
	again := a.CallWith("POST", "/me/withdrawals", host.Access, map[string]any{"amountKobo": 10000000}, key).Expect(t, 201, "").Data["withdrawal"].(map[string]any)
	if first["id"] != again["id"] || first["status"] != "queued" {
		t.Fatalf("retrying gave a second withdrawal: %v %v", first, again)
	}
	if _, available, inFlight := balances(t, a, host); available != 4220000 || inFlight != 10000000 {
		t.Fatalf("after asking: available %v, in flight %v", available, inFlight)
	}

	// The worker sends it; Paystack pays ₦99,700 and it's done. (Other
	// tests' withdrawals in the same database may be handled too.)
	if handled, err := a.Wallet.SendWithdrawals(context.Background()); err != nil || handled < 1 {
		t.Fatalf("handled %d (%v)", handled, err)
	}
	reference := referenceOf(t, a, first["id"].(string))
	if transfer, ok := a.Paystack.Sent()[reference]; !ok || transfer.Amount != 9970000 || transfer.Recipient != "RCP_058_6789" {
		t.Fatalf("transfer: %+v", transfer)
	}
	sentBefore := len(a.Paystack.Sent())
	done := a.Call("GET", "/me/withdrawals/"+first["id"].(string), host.Access, nil).Expect(t, 200, "").Data["withdrawal"].(map[string]any)
	if done["status"] != "paid" {
		t.Fatalf("withdrawal: %v", done)
	}
	if _, available, inFlight := balances(t, a, host); available != 4220000 || inFlight != 0 {
		t.Fatalf("after paying: available %v, in flight %v", available, inFlight)
	}
	// Running the job again sends nothing.
	a.Wallet.SendWithdrawals(context.Background())
	if len(a.Paystack.Sent()) != sentBefore {
		t.Fatal("a withdrawal was sent twice")
	}
	// Vera: ₦300 fee minus Paystack's ₦100 charge.
	var payoutRevenue int64
	a.Pool.QueryRow(context.Background(), `SELECT sum(CASE WHEN to_account = 'vera' THEN amount_kobo ELSE -amount_kobo END)
		FROM ledger_entries WHERE withdrawal_id = $1 AND (to_account = 'vera' OR from_account = 'vera')`, first["id"]).Scan(&payoutRevenue)
	if payoutRevenue != 20000 {
		t.Fatalf("Vera kept %d kobo from the withdrawal", payoutRevenue)
	}

	// An account with money can't be deleted.
	if found := fmt.Sprint(a.Call("GET", "/me/deletion", host.Access, nil).Expect(t, 200, "").Data); !contains(found, "MONEY_IN_WALLET") {
		t.Fatalf("deletion check: %v", found)
	}
}

func TestFailedAndLostTransfers(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e, _ := sellOut(t, a, host, fan, 2000000, 1, "passed_on") // ₦20,000 to the organizer
	endDate(t, a, e.dateID, 25*time.Hour)
	a.Wallet.Settle(context.Background())
	setPayoutAccount(t, a, host)
	ctx := context.Background()
	requeue := func() {
		a.Pool.Exec(ctx, "UPDATE withdrawals SET next_attempt_at = now() WHERE user_id = $1", host.UserID)
	}

	// Paystack refuses (Vera's balance is low): it retries, and the money
	// stays out of the wallet meanwhile.
	a.Paystack.FailTransfers = true
	w := a.Call("POST", "/me/withdrawals", host.Access, map[string]any{"amountKobo": 1000000}).Expect(t, 201, "").Data["withdrawal"].(map[string]any)
	a.Wallet.SendWithdrawals(ctx)
	if _, available, inFlight := balances(t, a, host); available != 1000000 || inFlight != 1000000 {
		t.Fatalf("while retrying: %v %v", available, inFlight)
	}
	// After 8 tries it gives up and the money comes back.
	a.Pool.Exec(ctx, "UPDATE withdrawals SET attempts = 8, next_attempt_at = now() WHERE id = $1", w["id"])
	a.Wallet.SendWithdrawals(ctx)
	if _, available, inFlight := balances(t, a, host); available != 2000000 || inFlight != 0 {
		t.Fatalf("after giving up: %v %v", available, inFlight)
	}
	a.Paystack.FailTransfers = false

	// The answer gets lost: the transfer is looked up, never sent twice.
	a.Paystack.DropTransferAnswers = true
	lost := a.Call("POST", "/me/withdrawals", host.Access, map[string]any{"amountKobo": 1000000}).Expect(t, 201, "").Data["withdrawal"].(map[string]any)
	a.Wallet.SendWithdrawals(ctx)
	requeue()
	a.Wallet.SendWithdrawals(ctx)
	if transfer, ok := a.Paystack.Sent()[referenceOf(t, a, lost["id"].(string))]; !ok || transfer.Status != "success" {
		t.Fatalf("the lost transfer: %+v", transfer)
	}
	if _, available, inFlight := balances(t, a, host); available != 1000000 || inFlight != 0 {
		t.Fatalf("after the lost answer: %v %v", available, inFlight)
	}

	// Paystack is still working on one; its webhook finishes it. A transfer
	// that bounces back after being paid returns the money, fee and all.
	a.Paystack.TransferStatus = "pending"
	pending := a.Call("POST", "/me/withdrawals", host.Access, map[string]any{"amountKobo": 1000000}).Expect(t, 201, "").Data["withdrawal"].(map[string]any)
	a.Wallet.SendWithdrawals(ctx)
	reference := referenceOf(t, a, pending["id"].(string))
	a.Paystack.SetTransferStatus(reference, "success")
	body, signature := a.Paystack.TransferWebhook("transfer.success", reference)
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": signature}).Expect(t, 200, "")
	if _, available, inFlight := balances(t, a, host); available != 0 || inFlight != 0 {
		t.Fatalf("after the webhook: %v %v", available, inFlight)
	}
	a.Paystack.SetTransferStatus(reference, "reversed")
	body, signature = a.Paystack.TransferWebhook("transfer.reversed", reference)
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": signature}).Expect(t, 200, "")
	if _, available, _ := balances(t, a, host); available != 1000000 {
		t.Fatalf("after the reversal: %v", available)
	}
	// A forged webhook changes nothing.
	body, _ = a.Paystack.TransferWebhook("transfer.failed", reference)
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"x-paystack-signature": "forged"}).Expect(t, 401, "UNAUTHORIZED")
}

func referenceOf(t *testing.T, a *testapp.App, withdrawalID string) string {
	t.Helper()
	var reference string
	if err := a.Pool.QueryRow(context.Background(), "SELECT reference FROM withdrawals WHERE id = $1", withdrawalID).Scan(&reference); err != nil {
		t.Fatal(err)
	}
	return reference
}

func TestWithdrawalsCantOverspend(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e, _ := sellOut(t, a, host, fan, 1000000, 1, "passed_on") // ₦10,000
	endDate(t, a, e.dateID, 25*time.Hour)
	a.Wallet.Settle(context.Background())
	setPayoutAccount(t, a, host)

	var wg sync.WaitGroup
	statuses := make([]int, 10)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i] = a.Call("POST", "/me/withdrawals", host.Access, map[string]any{"amountKobo": 800000}).Status
		}()
	}
	wg.Wait()
	created := 0
	for _, status := range statuses {
		if status == 201 {
			created++
		}
	}
	if _, available, inFlight := balances(t, a, host); created != 1 || available != 200000 || inFlight != 800000 {
		t.Fatalf("%d withdrawals went through; available %v, in flight %v", created, available, inFlight)
	}
}

func TestCancellingChargesPaystacksFeesToTheOrganizer(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	fan := a.SignUp("Fan")
	e, orderID := sellOut(t, a, host, fan, 500000, 2, "absorbed")

	// Before cancelling, the organizer sees what it will cost: Paystack
	// keeps 1.5% + ₦100 of the ₦10,000 payment.
	preview := a.Call("GET", "/events/"+e.id+"/cancel/preview", host.Access, nil).Expect(t, 200, "").Data
	if preview["refundKobo"] != float64(1000000) || preview["costKobo"] != float64(25000) || preview["tickets"] != float64(2) {
		t.Fatalf("preview: %v", preview)
	}
	result := a.Call("POST", "/events/"+e.id+"/cancel", host.Access, nil).Expect(t, 200, "").Data
	if result["costKobo"] != float64(25000) {
		t.Fatalf("cancellation: %v", result)
	}
	if sent, err := a.Tickets.SendRefunds(context.Background()); err != nil || sent != 1 {
		t.Fatalf("refunds sent %d (%v)", sent, err)
	}
	// The organizer's ₦9,300 share went back to the buyer, and the ₦250
	// Paystack kept is charged to them; Vera's fee went back too.
	if pending, available, _ := balances(t, a, host); pending != -25000 || available != 0 {
		t.Fatalf("after refunds: pending %v, available %v", pending, available)
	}
	if kept := veraKept(t, a, e.id); kept != 0 {
		t.Fatalf("Vera kept %d kobo from a cancelled event", kept)
	}
	activity := a.Call("GET", "/me/wallet/activity", host.Access, nil).Expect(t, 200, "").Data["items"].([]any)
	kinds := map[string]bool{}
	for _, item := range activity {
		kinds[item.(map[string]any)["kind"].(string)] = true
	}
	if !kinds["refund"] || !kinds["cancellation_cost"] || !kinds["sale"] {
		t.Fatalf("activity: %v", activity)
	}
	// Sending again writes nothing twice.
	a.Tickets.SendRefunds(context.Background())
	var refunds int
	a.Pool.QueryRow(context.Background(), "SELECT count(*) FROM ledger_entries WHERE order_id = $1 AND kind = 'refund'", orderID).Scan(&refunds)
	if refunds != 2 {
		t.Fatalf("%d refund rows", refunds)
	}
	// Cancelled dates are refunded, never settled.
	endDate(t, a, e.dateID, 48*time.Hour)
	a.Wallet.Settle(context.Background())
	if _, available, _ := balances(t, a, host); available != 0 {
		t.Fatalf("a cancelled date settled: %v", available)
	}
}

func TestTransferCost(t *testing.T) {
	for _, c := range []struct{ amount, cost int64 }{
		{100_000, 1_000}, {500_000, 1_000}, {500_100, 2_500}, {999_900, 2_500}, {1_000_000, 7_500},
		{5_000_000, 7_500}, {5_000_100, 10_000}, {1_000_000_000, 10_000},
	} {
		if got := wallet.TransferCost(c.amount); got != c.cost {
			t.Errorf("TransferCost(%d) = %d, want %d", c.amount, got, c.cost)
		}
	}
}

func TestRemovingAPayoutAccount(t *testing.T) {
	a := testapp.New(t)
	host := a.SignUp("Host")
	a.Call("DELETE", "/me/payout-account", host.Access, nil).Expect(t, 404, "NO_PAYOUT_ACCOUNT")
	setPayoutAccount(t, a, host)

	// Not while a withdrawal to it is on its way.
	if _, err := a.Pool.Exec(context.Background(), `INSERT INTO withdrawals (user_id, amount_kobo, fee_kobo, cost_kobo, sent_kobo, currency, bank_name, account_name, account_last4, recipient_code, reference, status)
		SELECT user_id, 100000, 0, 0, 100000, 'NGN', bank_name, account_name, account_last4, recipient_code, 'test-'||gen_random_uuid(), 'sending' FROM payout_accounts WHERE user_id = $1`, host.UserID); err != nil {
		t.Fatalf("staging a withdrawal in flight: %v", err)
	}
	a.Call("DELETE", "/me/payout-account", host.Access, nil).Expect(t, 409, "WITHDRAWAL_IN_PROGRESS")
	a.Pool.Exec(context.Background(), "UPDATE withdrawals SET status = 'paid' WHERE user_id = $1", host.UserID)

	a.Call("DELETE", "/me/payout-account", host.Access, nil).Expect(t, 200, "")
	if account := a.Call("GET", "/me/wallet", host.Access, nil).Expect(t, 200, "").Data["payoutAccount"]; account != nil {
		t.Fatalf("still has an account: %v", account)
	}
}
