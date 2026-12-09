-- name: SocketState :one
-- What an open socket re-checks every minute: whether its session is still
-- live, and who its owner has blocked or been blocked by, so things those
-- people write aren't delivered to it.
SELECT EXISTS (
    SELECT 1 FROM sessions s JOIN users u ON u.id = s.user_id AND u.deleted_at IS NULL
    WHERE s.id = sqlc.arg('session_id') AND s.user_id = sqlc.arg('user_id')
      AND s.revoked_at IS NULL AND s.expires_at > now()
) AS live,
ARRAY(
    SELECT b.blocked_id FROM blocks b WHERE b.blocker_id = sqlc.arg('user_id')::uuid
    UNION
    SELECT b.blocker_id FROM blocks b WHERE b.blocked_id = sqlc.arg('user_id')::uuid
)::text[] AS blocked;

-- name: Publish :exec
-- Hands events to every API instance, but only when the surrounding
-- transaction commits: Postgres holds NOTIFY until then and drops it on
-- rollback.
SELECT pg_notify('vera_realtime', payload) FROM unnest(sqlc.arg('payloads')::text[]) AS payload;
