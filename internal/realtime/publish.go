// Package realtime pushes changes to open apps and web pages over a
// WebSocket. Nothing is sent over the socket by the client except asking to
// follow a topic: every change goes through the normal HTTP endpoints, and
// the socket only says it happened.
//
// Events are published with Postgres NOTIFY inside the transaction that
// makes the change, so they go out only if it commits, and reach every API
// instance. Delivery is at most once: an app that reconnects refetches over
// HTTP, which stays the source of truth.
package realtime

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/realtime/realtimedb"
)

// channel is the one Postgres NOTIFY channel every instance listens on.
const channel = "vera_realtime"

// maxPayload keeps under Postgres's 8000-byte NOTIFY limit, which would
// otherwise fail the whole transaction.
const maxPayload = 7500

// Event is one change on one topic. Topics are "user:<id>" (only that
// person), and per-feature topics like "event:<id>" that a client joins.
type Event struct {
	Topic string `json:"topic"`
	Type  string `json:"type"`
	Data  any    `json:"data,omitempty"`
	// From is who wrote what the event carries, when a person did. Sockets
	// of anyone either side of a block with them don't get it.
	From string `json:"from,omitempty"`
}

// UserTopic is where everything for one person goes. A socket joins its
// owner's on connect and can't join anyone else's.
func UserTopic(userID string) string { return "user:" + userID }

type Publisher struct{}

func NewPublisher() *Publisher { return &Publisher{} }

// Publish queues events to go out when tx commits, in one round trip. An
// event too large for NOTIFY goes as "resync" for its topic, telling
// clients to refetch.
func (p *Publisher) Publish(ctx context.Context, tx pgx.Tx, events ...Event) error {
	if len(events) == 0 {
		return nil
	}
	payloads := make([]string, 0, len(events))
	for _, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			return fmt.Errorf("realtime: encoding %s: %w", event.Type, err)
		}
		if len(encoded) > maxPayload {
			encoded, _ = json.Marshal(Event{Topic: event.Topic, Type: "resync"})
		}
		payloads = append(payloads, string(encoded))
	}
	return realtimedb.New(tx).Publish(ctx, payloads)
}
