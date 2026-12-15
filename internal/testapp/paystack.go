//go:build integration

package testapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakePaystackSecret = "sk_test_fake_paystack_secret"

// FakePaystack answers like Paystack's transaction API, so checkout can be
// tested end to end without the network.
type FakePaystack struct {
	server *httptest.Server
	mu     sync.Mutex
	// amounts started per reference, and which have been paid (and how much).
	started map[string]int64
	paid    map[string]int64
	// channels asked for per reference, and the cards payments were made with.
	channels map[string][]string
	cards    map[string]map[string]any
	// Charges counts saved-card charges that took money. ChargeAnswer picks
	// what the next ones do: "" succeed, "failed", "paused" (the bank wants a
	// look), "refused" (a 400), or "silence": charged, but the answer is lost.
	Charges      int
	ChargeAnswer string
	// Deactivated are the saved cards Vera asked Paystack to forget.
	Deactivated []string
	// FailInitialize makes the next initialize call fail.
	FailInitialize bool
	// FailRefunds makes refund calls fail until it's turned off.
	FailRefunds bool
	// Refunded is how much has been refunded per payment reference.
	Refunded map[string]int64
	// Transfers are payouts sent, by reference, with their status. Set
	// TransferStatus to choose what new transfers come back as ("success"
	// by default); FailTransfers makes Paystack refuse them.
	Transfers      map[string]*FakeTransfer
	TransferStatus string
	FailTransfers  bool
	// DropTransferAnswers makes the next transfer go through but its answer
	// get lost, as if the network failed.
	DropTransferAnswers bool
}

type FakeTransfer struct {
	Amount    int64
	Recipient string
	Status    string
}

// FakeAccountNumber resolves to FakeAccountName at any bank in FakeBanks.
const (
	FakeAccountNumber = "0123456789"
	FakeAccountName   = "ADA OBI"
)

var FakeBanks = []map[string]any{{"name": "Access Bank", "code": "044"}, {"name": "GTBank", "code": "058"}}

func newFakePaystack(t *testing.T) *FakePaystack {
	f := &FakePaystack{started: map[string]int64{}, paid: map[string]int64{}, channels: map[string][]string{}, cards: map[string]map[string]any{}, Refunded: map[string]int64{}, Transfers: map[string]*FakeTransfer{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *FakePaystack) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+fakePaystackSecret {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]any{"status": false, "message": "Invalid key"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/transaction/initialize":
		if f.FailInitialize {
			f.FailInitialize = false
			w.WriteHeader(http.StatusBadGateway)
			json.NewEncoder(w).Encode(map[string]any{"status": false, "message": "Down"})
			return
		}
		var body struct {
			Reference string   `json:"reference"`
			Amount    int64    `json:"amount"`
			Channels  []string `json:"channels"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.started[body.Reference] = body.Amount
		f.channels[body.Reference] = body.Channels
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "ok", "data": map[string]any{
			"authorization_url": "https://checkout.paystack.com/" + body.Reference, "access_code": "ac_" + body.Reference, "reference": body.Reference,
		}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/transaction/verify/"):
		reference := strings.TrimPrefix(r.URL.Path, "/transaction/verify/")
		amount, paid := f.paid[reference]
		status := "abandoned"
		if paid {
			status = "success"
		}
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "ok", "data": map[string]any{
			"status": status, "reference": reference, "amount": amount, "currency": "NGN", "paid_at": time.Now().UTC().Format(time.RFC3339),
			"authorization": f.cards[reference],
		}})
	case r.Method == http.MethodPost && r.URL.Path == "/transaction/charge_authorization":
		var body struct {
			Code      string `json:"authorization_code"`
			Email     string `json:"email"`
			Reference string `json:"reference"`
			Amount    int64  `json:"amount"`
			Metadata  string `json:"metadata"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		_, used := f.started[body.Reference]
		if used || body.Code == "" || body.Email == "" || f.ChargeAnswer == "refused" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"status": false, "message": "Duplicate Transaction Reference"})
			return
		}
		f.started[body.Reference] = body.Amount
		switch f.ChargeAnswer {
		case "failed":
			json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "Charge attempted", "data": map[string]any{
				"status": "failed", "reference": body.Reference, "amount": body.Amount, "currency": "NGN", "gateway_response": "Insufficient Funds"}})
			return
		case "paused":
			json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "Please, redirect your customer", "data": map[string]any{
				"paused": true, "reference": body.Reference, "authorization_url": "https://checkout.paystack.com/resume/" + body.Reference}})
			return
		}
		f.Charges++
		f.paid[body.Reference] = body.Amount
		if f.ChargeAnswer == "silence" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "Charge attempted", "data": map[string]any{
			"status": "success", "reference": body.Reference, "amount": body.Amount, "currency": "NGN", "paid_at": time.Now().UTC().Format(time.RFC3339)}})
	case r.Method == http.MethodPost && r.URL.Path == "/customer/authorization/deactivate":
		var body struct {
			Code string `json:"authorization_code"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.Deactivated = append(f.Deactivated, body.Code)
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "Authorization has been deactivated"})
	case r.Method == http.MethodPost && r.URL.Path == "/refund":
		var body struct {
			Transaction string `json:"transaction"`
			Amount      int64  `json:"amount"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if f.FailRefunds || f.paid[body.Transaction] == 0 {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"status": false, "message": "Transaction not refundable"})
			return
		}
		if body.Amount == 0 {
			body.Amount = f.paid[body.Transaction] // no amount: the whole payment, as Paystack does
		}
		f.Refunded[body.Transaction] += body.Amount
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "Refund has been queued for processing", "data": map[string]any{"status": "pending"}})
	case r.Method == http.MethodGet && r.URL.Path == "/bank":
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "ok", "data": FakeBanks})
	case r.Method == http.MethodGet && r.URL.Path == "/bank/resolve":
		if r.URL.Query().Get("account_number") != FakeAccountNumber {
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]any{"status": false, "message": "Could not resolve account name"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "ok", "data": map[string]any{
			"account_number": FakeAccountNumber, "account_name": FakeAccountName}})
	case r.Method == http.MethodPost && r.URL.Path == "/transferrecipient":
		var body struct {
			AccountNumber string `json:"account_number"`
			BankCode      string `json:"bank_code"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "ok", "data": map[string]any{
			"recipient_code": "RCP_" + body.BankCode + "_" + body.AccountNumber[len(body.AccountNumber)-4:]}})
	case r.Method == http.MethodPost && r.URL.Path == "/transfer":
		var body struct {
			Amount    int64  `json:"amount"`
			Recipient string `json:"recipient"`
			Reference string `json:"reference"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if f.FailTransfers {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"status": false, "message": "Your balance is not enough to fulfil this request"})
			return
		}
		if _, used := f.Transfers[body.Reference]; used {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"status": false, "message": "Transfer reference already used"})
			return
		}
		status := f.TransferStatus
		if status == "" {
			status = "success"
		}
		f.Transfers[body.Reference] = &FakeTransfer{Amount: body.Amount, Recipient: body.Recipient, Status: status}
		if f.DropTransferAnswers {
			f.DropTransferAnswers = false
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "ok", "data": map[string]any{
			"reference": body.Reference, "status": status, "transfer_code": "TRF_" + body.Reference}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/transfer/verify/"):
		reference := strings.TrimPrefix(r.URL.Path, "/transfer/verify/")
		transfer, ok := f.Transfers[reference]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"status": false, "message": "Transfer not found"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "ok", "data": map[string]any{
			"reference": reference, "status": transfer.Status, "transfer_code": "TRF_" + reference}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// SetTransferStatus changes what Paystack says about a sent transfer.
func (f *FakePaystack) SetTransferStatus(reference, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Transfers[reference].Status = status
}

// TransferWebhook builds a signed transfer webhook.
func (f *FakePaystack) TransferWebhook(event, reference string) (body []byte, signature string) {
	body, _ = json.Marshal(map[string]any{"event": event, "data": map[string]any{"reference": reference, "status": strings.TrimPrefix(event, "transfer.")}})
	return body, Sign(body)
}

// Sent is the transfers sent so far.
func (f *FakePaystack) Sent() map[string]FakeTransfer {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]FakeTransfer{}
	for k, v := range f.Transfers {
		out[k] = *v
	}
	return out
}

// RefundedFor is how much has been refunded for a payment.
func (f *FakePaystack) RefundedFor(reference string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Refunded[reference]
}

// Pay marks a payment as made for the amount that was asked.
func (f *FakePaystack) Pay(reference string) { f.PayAmount(reference, -1) }

// PayByCard marks a payment as made with a card, as Paystack describes it.
func (f *FakePaystack) PayByCard(reference string, card map[string]any) {
	f.mu.Lock()
	f.cards[reference] = card
	f.mu.Unlock()
	f.Pay(reference)
}

// SaveCard puts a card on someone's account, as paying with one and asking
// to keep it does, and returns its id.
func (a *App) SaveCard(who SignedIn) string {
	a.t.Helper()
	reference := "VRX-" + who.UserID
	if _, err := a.Pool.Exec(context.Background(), "INSERT INTO card_save_requests (reference, user_id, email) VALUES ($1, $2, $3)", reference, who.UserID, who.Email); err != nil {
		a.t.Fatal(err)
	}
	a.Paystack.PayByCard(reference, map[string]any{"authorization_code": "AUTH_" + who.UserID, "signature": "SIG_" + who.UserID, "channel": "card",
		"reusable": true, "brand": "visa", "last4": "4081", "exp_month": "12", "exp_year": "2031"})
	body, signature := a.Paystack.Webhook(reference)
	a.Raw("POST", "/webhooks/paystack", body, map[string]string{"X-Paystack-Signature": signature}).Expect(a.t, 200, "")
	return a.Call("GET", "/me/payment-options", who.Access, nil).Expect(a.t, 200, "").Data["cards"].([]any)[0].(map[string]any)["id"].(string)
}

// ChannelsFor is what a checkout page was limited to.
func (f *FakePaystack) ChannelsFor(reference string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.channels[reference]
}

// PayAmount marks a payment as made for a given amount (-1: what was asked).
func (f *FakePaystack) PayAmount(reference string, amount int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if amount < 0 {
		amount = f.started[reference]
	}
	f.paid[reference] = amount
}

// Webhook builds a signed charge.success webhook for a payment.
func (f *FakePaystack) Webhook(reference string) (body []byte, signature string) {
	f.mu.Lock()
	amount, card := f.paid[reference], f.cards[reference]
	f.mu.Unlock()
	body, _ = json.Marshal(map[string]any{"event": "charge.success", "data": map[string]any{
		"status": "success", "reference": reference, "amount": amount, "currency": "NGN", "paid_at": time.Now().UTC().Format(time.RFC3339),
		"authorization": card,
	}})
	return body, Sign(body)
}

// Sign signs a body with the fake secret, as Paystack signs webhooks.
func Sign(body []byte) string {
	mac := hmac.New(sha512.New, []byte(fakePaystackSecret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
