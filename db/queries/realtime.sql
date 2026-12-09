-- name: SessionLive :one
-- Whether a socket may stay open: its session not ended or expired, and
-- the account not deleted. Asked of the database, not the Redis list of
-- revocations, because that list forgets a session once its access
-- tokens can no longer be used, and a socket outlives them.
SELECT EXISTS (
    SELECT 1 FROM sessions s JOIN users u ON u.id = s.user_id AND u.deleted_at IS NULL
    WHERE s.id = sqlc.arg('session_id') AND s.user_id = sqlc.arg('user_id')
      AND s.revoked_at IS NULL AND s.expires_at > now()
);

-- name: Publish :exec
-- Hands events to every API instance, but only when the surrounding
-- transaction commits: Postgres holds NOTIFY until then and drops it on
-- rollback.
SELECT pg_notify('vera_realtime', payload) FROM unnest(sqlc.arg('payloads')::text[]) AS payload;
