// Package paystack talks to Paystack: starting a payment, checking one, and
// telling Paystack's webhooks from forgeries.
//
// Only what Paystack documents is used: POST /transaction/initialize,
// GET /transaction/verify/:reference, POST /transaction/charge_authorization,
// and the x-paystack-signature header
// (HMAC-SHA512 of the raw body with the secret key).
package paystack

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// ErrNotConfigured means there's no secret key, so paid checkout is off.
var ErrNotConfigured = errors.New("paystack: no secret key configured")

// APIError is Paystack answering, but saying no.
type APIError struct {
	Method, Path string
	StatusCode   int
	Message      string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("paystack: %s %s failed (%d): %s", e.Method, e.Path, e.StatusCode, e.Message)
}

// NotFound reports whether Paystack said what was asked for doesn't exist.
func NotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// Refused reports whether Paystack answered and said no (as opposed to not
// answering at all, when the outcome is unknown).
func Refused(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode < 500
}

type Client struct {
	secret  string
	baseURL string
	http    *http.Client
}

func New(secret, baseURL string) *Client {
	return &Client{
		secret: secret, baseURL: baseURL,
		// Paystack is the one call allowed to be slow; it still can't hang a request.
		http: &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *Client) Configured() bool { return c != nil && c.secret != "" }

type envelope struct {
	Status  bool            `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (c *Client) call(ctx context.Context, method, path string, body any, out any) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.secret)
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("paystack: %s %s: %w", method, path, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("paystack: reading response: %w", err)
	}
	var parsed envelope
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("paystack: %s %s answered %d with something that isn't JSON", method, path, response.StatusCode)
	}
	if response.StatusCode >= 300 || !parsed.Status {
		// Paystack's message can name the customer; it goes to logs, never to clients.
		return &APIError{Method: method, Path: path, StatusCode: response.StatusCode, Message: parsed.Message}
	}
	if out != nil {
		return json.Unmarshal(parsed.Data, out)
	}
	return nil
}

type InitializeRequest struct {
	Email       string         `json:"email"`
	AmountKobo  int64          `json:"amount"`
	Currency    string         `json:"currency"`
	Reference   string         `json:"reference"`
	CallbackURL string         `json:"callback_url,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	// Channels limits the checkout page to these ways to pay; none means
	// everything the account offers.
	Channels []string `json:"channels,omitempty"`
}

type Initialized struct {
	AuthorizationURL string `json:"authorization_url"`
	AccessCode       string `json:"access_code"`
	Reference        string `json:"reference"`
}

func (c *Client) Initialize(ctx context.Context, in InitializeRequest) (Initialized, error) {
	var out Initialized
	err := c.call(ctx, http.MethodPost, "/transaction/initialize", in, &out)
	return out, err
}

// Transaction is what Paystack says about a payment, verified or webhooked.
type Transaction struct {
	Status     string    `json:"status"` // "success" is the only paid state
	Reference  string    `json:"reference"`
	AmountKobo int64     `json:"amount"`
	Currency   string    `json:"currency"`
	PaidAt     time.Time `json:"paid_at"`
	// FeesKobo is what Paystack kept for processing it, when it says.
	FeesKobo int64 `json:"fees"`
	// Authorization is the card it was paid with, when it was a card.
	Authorization Authorization `json:"authorization"`
	// Paused: the bank wants the customer to approve a saved card's charge
	// on the page at AuthorizationURL.
	Paused           bool   `json:"paused"`
	AuthorizationURL string `json:"authorization_url"`
	// GatewayResponse is why a charge failed, for logs.
	GatewayResponse string `json:"gateway_response"`
}

// Authorization is a way someone paid, as Paystack keeps it. Reusable ones
// can be charged again with Code and the same email.
type Authorization struct {
	Code      string `json:"authorization_code"`
	Signature string `json:"signature"`
	Channel   string `json:"channel"`
	Reusable  bool   `json:"reusable"`
	Brand     string `json:"brand"`
	Last4     string `json:"last4"`
	ExpMonth  string `json:"exp_month"`
	ExpYear   string `json:"exp_year"`
	Bank      string `json:"bank"`
}

// UnmarshalJSON reads whatever is there and never fails: what it holds
// differs between cards, transfers and USSD, and a surprise in it must not
// stop a payment from being confirmed.
func (a *Authorization) UnmarshalJSON(raw []byte) error {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil //nolint:nilerr // see above
	}
	text := func(name string) string {
		switch v := fields[name].(type) {
		case string:
			return v
		case float64:
			return fmt.Sprintf("%02.0f", v)
		}
		return ""
	}
	*a = Authorization{Code: text("authorization_code"), Signature: text("signature"), Channel: text("channel"), Brand: text("brand"),
		Last4: text("last4"), ExpMonth: text("exp_month"), ExpYear: text("exp_year"), Bank: text("bank")}
	a.Reusable, _ = fields["reusable"].(bool)
	return nil
}

// ChargeRequest charges a card someone saved. The reference makes it safe
// to lose the answer: Paystack won't charge the same one twice.
type ChargeRequest struct {
	AuthorizationCode string `json:"authorization_code"`
	Email             string `json:"email"`
	AmountKobo        int64  `json:"amount"`
	Currency          string `json:"currency"`
	Reference         string `json:"reference"`
	// Metadata is a JSON object, as text.
	Metadata string `json:"metadata,omitempty"`
}

func (c *Client) ChargeAuthorization(ctx context.Context, in ChargeRequest) (Transaction, error) {
	var out Transaction
	err := c.call(ctx, http.MethodPost, "/transaction/charge_authorization", in, &out)
	return out, err
}

// DeactivateAuthorization stops a saved card from ever being charged again.
func (c *Client) DeactivateAuthorization(ctx context.Context, code string) error {
	return c.call(ctx, http.MethodPost, "/customer/authorization/deactivate", map[string]string{"authorization_code": code}, nil)
}

// EstimateFee is Paystack's charge for a local payment, for when a
// response doesn't say: 1.5% plus ₦100 (no ₦100 under ₦2,500), at most
// ₦2,000. https://paystack.com/pricing
func EstimateFee(amountKobo int64) int64 {
	if amountKobo <= 0 {
		return 0
	}
	fee := (amountKobo*150 + 5000) / 10000
	if amountKobo >= 250000 {
		fee += 10000
	}
	return min(fee, 200000)
}

// ProcessorFee is what Paystack kept for a payment: what it reported, or
// the estimate when it didn't.
func (t Transaction) ProcessorFee() int64 {
	if t.FeesKobo > 0 {
		return t.FeesKobo
	}
	return EstimateFee(t.AmountKobo)
}

func (c *Client) Verify(ctx context.Context, reference string) (Transaction, error) {
	var out Transaction
	err := c.call(ctx, http.MethodGet, "/transaction/verify/"+url.PathEscape(reference), nil, &out)
	return out, err
}

// ValidSignature checks a webhook really came from Paystack.
func (c *Client) ValidSignature(rawBody []byte, signature string) bool {
	if !c.Configured() || signature == "" {
		return false
	}
	mac := hmac.New(sha512.New, []byte(c.secret))
	mac.Write(rawBody)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(signature))
}

// Webhook is the part of a Paystack webhook Vera acts on.
type Webhook struct {
	Event string      `json:"event"`
	Data  Transaction `json:"data"`
}

// RefundRequest gives money back for a payment. AmountKobo may be less
// than was paid, for a part refund.
type RefundRequest struct {
	Transaction string `json:"transaction"` // the payment's reference
	// Left out, Paystack refunds the whole transaction.
	AmountKobo int64  `json:"amount,omitempty"`
	Currency   string `json:"currency,omitempty"`
}

// Refund asks Paystack to return money to the card or account that paid.
// Paystack accepting it isn't the money arriving; that follows in days.
func (c *Client) Refund(ctx context.Context, in RefundRequest) error {
	return c.call(ctx, http.MethodPost, "/refund", in, nil)
}

// ---- banks and transfers ----

type Bank struct {
	Name string `json:"name"`
	Code string `json:"code"`
}

// Banks lists the Nigerian banks Paystack can pay into.
func (c *Client) Banks(ctx context.Context) ([]Bank, error) {
	var out []Bank
	err := c.call(ctx, http.MethodGet, "/bank?country=nigeria&currency=NGN&perPage=1000", nil, &out)
	return out, err
}

type ResolvedAccount struct {
	AccountNumber string `json:"account_number"`
	AccountName   string `json:"account_name"`
}

// ResolveAccount looks up the name on a bank account.
func (c *Client) ResolveAccount(ctx context.Context, accountNumber, bankCode string) (ResolvedAccount, error) {
	var out ResolvedAccount
	query := url.Values{"account_number": {accountNumber}, "bank_code": {bankCode}}
	err := c.call(ctx, http.MethodGet, "/bank/resolve?"+query.Encode(), nil, &out)
	return out, err
}

type RecipientRequest struct {
	Type          string `json:"type"` // "nuban" for Nigerian bank accounts
	Name          string `json:"name"`
	AccountNumber string `json:"account_number"`
	BankCode      string `json:"bank_code"`
	Currency      string `json:"currency"`
}

type Recipient struct {
	RecipientCode string `json:"recipient_code"`
	Details       struct {
		AccountName string `json:"account_name"`
		BankName    string `json:"bank_name"`
	} `json:"details"`
}

// CreateRecipient saves a bank account with Paystack to send transfers to.
func (c *Client) CreateRecipient(ctx context.Context, in RecipientRequest) (Recipient, error) {
	var out Recipient
	err := c.call(ctx, http.MethodPost, "/transferrecipient", in, &out)
	return out, err
}

type TransferRequest struct {
	Source     string `json:"source"` // "balance"
	AmountKobo int64  `json:"amount"`
	Recipient  string `json:"recipient"`
	Reference  string `json:"reference"`
	Reason     string `json:"reason"`
	Currency   string `json:"currency"`
}

type Transfer struct {
	Reference    string `json:"reference"`
	Status       string `json:"status"` // success, pending, failed, reversed, otp...
	TransferCode string `json:"transfer_code"`
}

// SendTransfer pays out from Vera's Paystack balance. The reference makes
// it safe to look up later; Paystack refuses a reference used before.
func (c *Client) SendTransfer(ctx context.Context, in TransferRequest) (Transfer, error) {
	var out Transfer
	err := c.call(ctx, http.MethodPost, "/transfer", in, &out)
	return out, err
}

// VerifyTransfer asks how a transfer went.
func (c *Client) VerifyTransfer(ctx context.Context, reference string) (Transfer, error) {
	var out Transfer
	err := c.call(ctx, http.MethodGet, "/transfer/verify/"+url.PathEscape(reference), nil, &out)
	return out, err
}
