package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Expo sends pushes through Expo's push service, which the app registers
// with. Only what Expo documents is used: POST /--/api/v2/push/send with up
// to 100 messages, answered by one ticket per message in the same order.
type Expo struct {
	baseURL     string
	accessToken string
	http        *http.Client
}

// ExpoBatch is the most messages Expo takes in one request.
const ExpoBatch = 100

func NewExpo(baseURL, accessToken string) *Expo {
	return &Expo{baseURL: baseURL, accessToken: accessToken, http: &http.Client{Timeout: 10 * time.Second}}
}

// PushMessage is one push to one phone.
type PushMessage struct {
	To        string         `json:"to"`
	Title     string         `json:"title"`
	Body      string         `json:"body"`
	Data      map[string]any `json:"data,omitempty"`
	Sound     string         `json:"sound,omitempty"`
	Badge     *int           `json:"badge,omitempty"`
	ChannelID string         `json:"channelId,omitempty"`
}

// PushResult is Expo's answer for one message.
type PushResult struct {
	OK bool
	// Unregistered means the phone no longer accepts pushes for this token.
	Unregistered bool
}

type expoTicket struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Details struct {
		Error string `json:"error"`
	} `json:"details"`
}

// Send pushes one batch. An error means Expo didn't take the batch (it may
// be retried); per-message failures come back in the results.
func (e *Expo) Send(ctx context.Context, messages []PushMessage) ([]PushResult, error) {
	if len(messages) == 0 {
		return nil, nil
	}
	if len(messages) > ExpoBatch {
		return nil, fmt.Errorf("expo: %d messages is over the batch size of %d", len(messages), ExpoBatch)
	}
	body, err := json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, e.baseURL+"/--/api/v2/push/send", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if e.accessToken != "" {
		request.Header.Set("Authorization", "Bearer "+e.accessToken)
	}
	response, err := e.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("expo: sending pushes: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("expo: reading the answer: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		// The body can echo tokens back, so it stays out of the error.
		return nil, fmt.Errorf("expo: push request failed with status %d", response.StatusCode)
	}
	var answer struct {
		Data []expoTicket `json:"data"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, fmt.Errorf("expo: decoding the answer: %w", err)
	}
	if len(answer.Data) != len(messages) {
		return nil, fmt.Errorf("expo: %d answers for %d messages", len(answer.Data), len(messages))
	}
	results := make([]PushResult, len(messages))
	for i, ticket := range answer.Data {
		results[i] = PushResult{OK: ticket.Status == "ok", Unregistered: ticket.Details.Error == "DeviceNotRegistered"}
	}
	return results, nil
}
