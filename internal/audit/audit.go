// Package audit writes the append-only record of sensitive actions.
package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/use-vera/backend/internal/httpx"
)

// Execer is a pool or a transaction. Money movements pass their transaction,
// so the change and its audit row commit together or not at all.
type Execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

type Event struct {
	// ActorID is the signed-in user, or empty for the system (jobs, webhooks).
	ActorID string
	// Action is a stable dotted name: "session.created", "wallet.withdrawal.requested".
	Action      string
	SubjectType string
	SubjectID   string
	// Metadata must never carry tokens, codes, passwords or card data.
	Metadata map[string]any
}

const insert = `
INSERT INTO audit_log (actor_id, action, subject_type, subject_id, ip, request_id, metadata)
VALUES (NULLIF($1, '')::uuid, $2, NULLIF($3, ''), NULLIF($4, ''), $5, NULLIF($6, ''), $7)`

// Record writes one event, taking the caller's address and request id from
// the request context when there is one.
func Record(ctx context.Context, db Execer, event Event) error {
	if event.Action == "" {
		return fmt.Errorf("audit: an event needs an action")
	}

	metadata := event.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("audit: encoding metadata: %w", err)
	}

	var ip *netip.Addr
	if parsed, err := netip.ParseAddr(httpx.ClientIP(ctx)); err == nil {
		ip = &parsed
	}

	if _, err := db.Exec(ctx, insert,
		event.ActorID, event.Action, event.SubjectType, event.SubjectID, ip, httpx.RequestID(ctx), encoded,
	); err != nil {
		return fmt.Errorf("audit: recording %s: %w", event.Action, err)
	}
	return nil
}
