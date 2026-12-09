// Package paystack talks to Paystack: starting a payment, checking one, and
// telling Paystack's webhooks from forgeries.
//
// Only what Paystack documents is used: POST /transaction/initialize,
// GET /transaction/verify/:reference, and the x-paystack-signature header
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
		return fmt.Errorf("paystack: %s %s failed (%d): %s", method, path, response.StatusCode, parsed.Message)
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
	AmountKobo  int64  `json:"amount"`
	Currency    string `json:"currency,omitempty"`
}

// Refund asks Paystack to return money to the card or account that paid.
// Paystack accepting it isn't the money arriving; that follows in days.
func (c *Client) Refund(ctx context.Context, in RefundRequest) error {
	return c.call(ctx, http.MethodPost, "/refund", in, nil)
}
