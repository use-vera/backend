-- name: GetUser :one
SELECT * FROM users WHERE id = $1 AND deleted_at IS NULL;

-- name: CreateUser :one
-- A double-tapped "Join" arrives twice; the second insert returns no row and
-- the caller signs the existing account in instead.
INSERT INTO users (email, full_name, phone_encrypted, marketing_opt_in, terms_accepted_at, last_sign_in_at)
VALUES ($1, $2, $3, $4, now(), now())
ON CONFLICT (email) DO NOTHING
RETURNING *;

-- name: SetUserPhone :exec
UPDATE users SET phone_encrypted = $2, updated_at = now() WHERE id = $1;

-- name: UpdateProfile :one
-- Only the fields the caller sent change; the rest keep their values.
UPDATE users SET
    full_name  = COALESCE(sqlc.narg('full_name'), full_name),
    handle     = COALESCE(sqlc.narg('handle'), handle),
    avatar_url = COALESCE(sqlc.narg('avatar_url'), avatar_url),
    bio        = COALESCE(sqlc.narg('bio'), bio),
    title      = COALESCE(sqlc.narg('title'), title),
    city       = COALESCE(sqlc.narg('city'), city),
    updated_at = now()
WHERE id = sqlc.arg('id') AND deleted_at IS NULL
RETURNING *;

-- name: HandleTaken :one
SELECT EXISTS (SELECT 1 FROM users WHERE handle = $1);

-- name: SaveEmailCode :one
-- Stores a fresh code unless the inbox is cooling down or has used up its
-- sends for the hour. No row back means the request was refused.
INSERT INTO email_codes (email, purpose, code_hash, expires_at, last_sent_at, window_started_at, sends_in_window)
VALUES (sqlc.arg('email'), sqlc.arg('purpose'), sqlc.arg('code_hash'), sqlc.arg('expires_at'), now(), now(), 1)
ON CONFLICT (email, purpose) DO UPDATE SET
    code_hash    = EXCLUDED.code_hash,
    expires_at   = EXCLUDED.expires_at,
    attempts     = 0,
    last_sent_at = now(),
    window_started_at = CASE
        WHEN email_codes.window_started_at > now() - sqlc.arg('send_window')::interval THEN email_codes.window_started_at
        ELSE now() END,
    sends_in_window = CASE
        WHEN email_codes.window_started_at > now() - sqlc.arg('send_window')::interval THEN email_codes.sends_in_window + 1
        ELSE 1 END
WHERE email_codes.last_sent_at <= now() - sqlc.arg('cooldown')::interval
  AND NOT (email_codes.window_started_at > now() - sqlc.arg('send_window')::interval
           AND email_codes.sends_in_window >= sqlc.arg('max_sends')::int)
RETURNING sends_in_window;

-- name: GetEmailCode :one
SELECT * FROM email_codes WHERE email = $1 AND purpose = $2;

-- name: CountCodeAttempt :one
-- Every check is counted before the code is compared, so guesses made at the
-- same moment can't share one attempt. No row back means expired or locked.
UPDATE email_codes SET attempts = attempts + 1
WHERE email = $1 AND purpose = $2 AND expires_at > now() AND attempts < sqlc.arg('max_attempts')::int
RETURNING code_hash;

-- name: DeleteEmailCode :execrows
-- Single use: of two requests carrying the same correct code, one deletes
-- the row and the other finds nothing.
DELETE FROM email_codes WHERE email = $1 AND purpose = $2 AND code_hash = $3;

-- name: GetSessionForRefresh :one
SELECT s.id, s.user_id, s.expires_at, s.revoked_at
FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.refresh_hash = $1 AND u.deleted_at IS NULL;

-- name: RotateSession :execrows
-- Swaps in the next refresh token, only if the presented one is still
-- current: of two refreshes racing, one wins.
UPDATE sessions SET
    previous_refresh_hash = refresh_hash,
    refresh_hash          = sqlc.arg('new_hash'),
    rotated_at            = now(),
    last_used_at          = now(),
    last_ip               = sqlc.arg('ip'),
    expires_at            = sqlc.arg('expires_at')
WHERE id = sqlc.arg('id') AND refresh_hash = sqlc.arg('old_hash') AND revoked_at IS NULL AND expires_at > now();

-- name: GetSessionByPreviousToken :one
SELECT id, user_id, rotated_at, revoked_at FROM sessions WHERE previous_refresh_hash = $1;

-- name: ListSessions :many
SELECT id, device_name, platform, app_version, created_at, last_used_at
FROM sessions
WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > now()
ORDER BY last_used_at DESC
LIMIT 50;

-- name: RevokeSession :execrows
-- Scoped to the owner: another person's session id matches nothing.
UPDATE sessions SET revoked_at = now(), revoked_reason = sqlc.arg('reason')
WHERE id = sqlc.arg('id') AND user_id = sqlc.arg('user_id') AND revoked_at IS NULL;

-- name: RevokeSessionByRefreshHash :one
UPDATE sessions SET revoked_at = now(), revoked_reason = 'signed_out'
WHERE refresh_hash = $1 AND revoked_at IS NULL
RETURNING id, user_id;

-- name: RevokeOtherSessions :many
UPDATE sessions SET revoked_at = now(), revoked_reason = sqlc.arg('reason')
WHERE user_id = sqlc.arg('user_id') AND id <> sqlc.arg('keep_id') AND revoked_at IS NULL
RETURNING id;

-- name: FindUserByEmail :one
-- Includes accounts being deleted, so sign-in can say so instead of
-- offering to create a second account on the same address.
SELECT * FROM users WHERE email = $1;

-- name: StartSession :one
-- Creates the device's session and stamps the sign-in, in one round trip.
WITH stamped AS (
    UPDATE users SET last_sign_in_at = now() WHERE users.id = sqlc.arg('user_id')
)
INSERT INTO sessions (user_id, refresh_hash, device_name, platform, app_version, user_agent, last_ip, expires_at)
VALUES (sqlc.arg('user_id'), sqlc.arg('refresh_hash'), sqlc.arg('device_name'), sqlc.arg('platform'),
        sqlc.arg('app_version'), sqlc.arg('user_agent'), sqlc.arg('ip'), sqlc.arg('expires_at'))
RETURNING id;
