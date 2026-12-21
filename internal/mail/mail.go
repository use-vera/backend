// Package mail sends email. Requests never call it directly: they queue a
// job and the worker sends, so no request waits on the email provider.
package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

type Message struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
	HTML    string `json:"html"`
	Text    string `json:"text"`
	// Inline are pictures the HTML shows as <img src="cid:ID">. They travel
	// with the email, so they show with no connection once it has arrived.
	Inline []InlineImage `json:"inline,omitempty"`
	// IdempotencyKey makes a retried send go once: the provider drops a
	// second request with the same key. The worker sets it per job.
	IdempotencyKey string `json:"-"`
}

// InlineImage is one PNG inside an email.
type InlineImage struct {
	ID  string `json:"id"`
	PNG []byte `json:"png"`
}

type Mailer interface {
	Send(ctx context.Context, message Message) error
}

// LogMailer writes the email to the log instead of sending it, so sign-in
// works on a laptop with no provider. The log then contains sign-in codes,
// which is why config refuses this mailer in staging and production.
type LogMailer struct{}

func (LogMailer) Send(_ context.Context, message Message) error {
	slog.Info("email (not sent: EMAIL_PROVIDER=log)", "to", message.To, "subject", message.Subject, "text", message.Text)
	return nil
}

// ResendMailer sends through Resend's HTTP API.
type ResendMailer struct {
	APIKey string
	From   string
	Client *http.Client
}

func NewResendMailer(apiKey, from string) *ResendMailer {
	return &ResendMailer{APIKey: apiKey, From: from, Client: &http.Client{Timeout: 10 * time.Second}}
}

func (m *ResendMailer) Send(ctx context.Context, message Message) error {
	fields := map[string]any{
		"from":    m.From,
		"to":      []string{message.To},
		"subject": message.Subject,
		"html":    message.HTML,
		"text":    message.Text,
	}
	if len(message.Inline) > 0 {
		attachments := make([]map[string]any, 0, len(message.Inline))
		for _, image := range message.Inline {
			attachments = append(attachments, map[string]any{
				"filename": image.ID + ".png", "content": image.PNG, "content_id": image.ID, // []byte encodes as base64
			})
		}
		fields["attachments"] = attachments
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+m.APIKey)
	request.Header.Set("Content-Type", "application/json")
	if message.IdempotencyKey != "" {
		request.Header.Set("Idempotency-Key", message.IdempotencyKey)
	}

	response, err := m.Client.Do(request)
	if err != nil {
		return fmt.Errorf("mail: reaching Resend: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode >= 300 {
		// The provider's reply can echo the message; keep only a short prefix.
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 300))
		return fmt.Errorf("mail: Resend answered %d: %s", response.StatusCode, detail)
	}
	return nil
}
