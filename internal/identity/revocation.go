package identity

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Revocations makes ending a session take effect at once, without a
// database query on every request.
//
// An access token is valid for a few minutes on its own. When a session
// ends, its id is written to Redis for a little longer than that; the route
// guard checks Redis, so the token stops working immediately. After the
// token would have expired anyway the entry is no longer needed, and the
// refresh token is already dead in Postgres.
type Revocations struct {
	redis redis.Cmdable
	ttl   time.Duration
}

func NewRevocations(client redis.Cmdable, accessTokenTTL time.Duration) *Revocations {
	return &Revocations{redis: client, ttl: accessTokenTTL + time.Minute}
}

func revokedKey(sessionID string) string { return "session:revoked:" + sessionID }

// Active implements auth.SessionChecker. If Redis can't be reached it
// returns the error and the request is refused: failing open would let a
// signed-out or stolen token keep working during an outage.
func (r *Revocations) Active(ctx context.Context, _ string, sessionID string) (bool, error) {
	revoked, err := r.redis.Exists(ctx, revokedKey(sessionID)).Result()
	if err != nil {
		return false, fmt.Errorf("identity: checking session: %w", err)
	}
	return revoked == 0, nil
}

// Revoke marks sessions as ended. It runs after the database change commits.
func (r *Revocations) Revoke(ctx context.Context, sessionIDs ...string) error {
	if len(sessionIDs) == 0 {
		return nil
	}
	pipeline := r.redis.Pipeline()
	for _, id := range sessionIDs {
		pipeline.Set(ctx, revokedKey(id), "1", r.ttl)
	}
	if _, err := pipeline.Exec(ctx); err != nil {
		return fmt.Errorf("identity: revoking sessions: %w", err)
	}
	return nil
}
