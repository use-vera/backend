//go:build integration

package testapp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/notify"
)

// FakeExpo stands in for Expo's push service and keeps what it was sent.
type FakeExpo struct {
	server *httptest.Server
	mu     sync.Mutex
	sent   []notify.PushMessage
	// gone are tokens Expo answers DeviceNotRegistered for.
	gone map[string]bool
}

func newFakeExpo(t *testing.T) *FakeExpo {
	f := &FakeExpo{gone: map[string]bool{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *FakeExpo) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/--/api/v2/push/send" {
		http.NotFound(w, r)
		return
	}
	var messages []notify.PushMessage
	if err := json.NewDecoder(r.Body).Decode(&messages); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	tickets := make([]map[string]any, 0, len(messages))
	for _, message := range messages {
		if f.gone[message.To] {
			tickets = append(tickets, map[string]any{"status": "error", "message": "not registered", "details": map[string]string{"error": "DeviceNotRegistered"}})
			continue
		}
		f.sent = append(f.sent, message)
		tickets = append(tickets, map[string]any{"status": "ok", "id": "ticket"})
	}
	json.NewEncoder(w).Encode(map[string]any{"data": tickets})
}

// Gone makes Expo say this token's phone no longer takes pushes.
func (f *FakeExpo) Gone(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gone[token] = true
}

// Sent is every push that reached a phone, oldest first.
func (f *FakeExpo) Sent() []notify.PushMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]notify.PushMessage(nil), f.sent...)
}

// EnqueuePush keeps the notification ids a real queue would hand the worker.
func (o *Outbox) EnqueuePush(_ context.Context, _ pgx.Tx, notificationIDs []string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.pushes = append(o.pushes, notificationIDs...)
	return nil
}

// DeliverPushes runs what the worker would for every queued push.
func (a *App) DeliverPushes() {
	a.t.Helper()
	a.Outbox.mu.Lock()
	ids := a.Outbox.pushes
	a.Outbox.pushes = nil
	a.Outbox.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	if err := a.Notify.Deliver(context.Background(), ids); err != nil {
		a.t.Fatalf("delivering pushes: %v", err)
	}
}

// EnqueueEmergencyAlert keeps the messages a real queue would hand the worker.
func (o *Outbox) EnqueueEmergencyAlert(_ context.Context, _ pgx.Tx, broadcastID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.alerts = append(o.alerts, broadcastID)
	return nil
}

// SendAlerts runs what the worker would for every queued emergency message
// and returns how many there were.
func (a *App) SendAlerts() int {
	a.t.Helper()
	a.Outbox.mu.Lock()
	ids := a.Outbox.alerts
	a.Outbox.alerts = nil
	a.Outbox.mu.Unlock()
	for _, id := range ids {
		if err := a.Safety.SendAlert(context.Background(), id); err != nil {
			a.t.Fatalf("sending emergency message: %v", err)
		}
	}
	return len(ids)
}
