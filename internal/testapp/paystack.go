//go:build integration

package testapp

import (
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
	// FailInitialize makes the next initialize call fail.
	FailInitialize bool
	// FailRefunds makes refund calls fail until it's turned off.
	FailRefunds bool
	// Refunded is how much has been refunded per payment reference.
	Refunded map[string]int64
}

func newFakePaystack(t *testing.T) *FakePaystack {
	f := &FakePaystack{started: map[string]int64{}, paid: map[string]int64{}, Refunded: map[string]int64{}}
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
			Reference string `json:"reference"`
			Amount    int64  `json:"amount"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.started[body.Reference] = body.Amount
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
		}})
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
		f.Refunded[body.Transaction] += body.Amount
		json.NewEncoder(w).Encode(map[string]any{"status": true, "message": "Refund has been queued for processing", "data": map[string]any{"status": "pending"}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// RefundedFor is how much has been refunded for a payment.
func (f *FakePaystack) RefundedFor(reference string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Refunded[reference]
}

// Pay marks a payment as made for the amount that was asked.
func (f *FakePaystack) Pay(reference string) { f.PayAmount(reference, -1) }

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
	amount := f.paid[reference]
	f.mu.Unlock()
	body, _ = json.Marshal(map[string]any{"event": "charge.success", "data": map[string]any{
		"status": "success", "reference": reference, "amount": amount, "currency": "NGN", "paid_at": time.Now().UTC().Format(time.RFC3339),
	}})
	return body, Sign(body)
}

// Sign signs a body with the fake secret, as Paystack signs webhooks.
func Sign(body []byte) string {
	mac := hmac.New(sha512.New, []byte(fakePaystackSecret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
