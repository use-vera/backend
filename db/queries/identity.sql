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
-- The phone is set (or cleared) only when set_phone is true.
UPDATE users SET
    full_name  = COALESCE(sqlc.narg('full_name'), full_name),
    handle     = COALESCE(sqlc.narg('handle'), handle),
    avatar_url = COALESCE(sqlc.narg('avatar_url'), avatar_url),
    bio        = COALESCE(sqlc.narg('bio'), bio),
    title      = COALESCE(sqlc.narg('title'), title),
    city       = COALESCE(sqlc.narg('city'), city),
    phone_encrypted = CASE WHEN sqlc.arg('set_phone')::boolean THEN sqlc.narg('phone_encrypted') ELSE phone_encrypted END,
    updated_at = now()
WHERE id = sqlc.arg('id') AND deleted_at IS NULL
RETURNING *;

-- name: UpdatePreferences :one
UPDATE users SET
    theme                = COALESCE(sqlc.narg('theme'), theme),
    weekly_digest        = COALESCE(sqlc.narg('weekly_digest'), weekly_digest),
    share_activity       = COALESCE(sqlc.narg('share_activity'), share_activity),
    marketing_opt_in     = COALESCE(sqlc.narg('marketing_opt_in'), marketing_opt_in),
    preferred_categories = COALESCE(sqlc.narg('preferred_categories')::text[], preferred_categories),
    push_reminders       = COALESCE(sqlc.narg('push_reminders'), push_reminders),
    push_resale          = COALESCE(sqlc.narg('push_resale'), push_resale),
    push_event_chat      = COALESCE(sqlc.narg('push_event_chat'), push_event_chat),
    push_social          = COALESCE(sqlc.narg('push_social'), push_social),
    push_watches         = COALESCE(sqlc.narg('push_watches'), push_watches),
    push_hosts           = COALESCE(sqlc.narg('push_hosts'), push_hosts),
    updated_at           = now()
WHERE id = sqlc.arg('id') AND deleted_at IS NULL
RETURNING *;

-- name: CompleteOnboarding :one
-- Finishing needs a handle; the app's say-so isn't enough. No row back means
-- there is no handle yet, or onboarding was already finished.
UPDATE users SET onboarding_completed_at = now(), updated_at = now()
WHERE id = $1 AND deleted_at IS NULL AND handle IS NOT NULL AND onboarding_completed_at IS NULL
RETURNING *;

-- name: SetPendingEmail :execrows
-- No row changed means the address is already this account's email.
UPDATE users SET pending_email = sqlc.arg('pending_email'), updated_at = now()
WHERE id = sqlc.arg('id') AND deleted_at IS NULL AND email <> sqlc.arg('pending_email');

-- name: ClearPendingEmail :exec
UPDATE users SET pending_email = NULL, updated_at = now() WHERE id = $1;

-- name: ConfirmEmailChange :one
-- Only the address the code was sent to can become the email. Another
-- account already using it fails on the unique index.
UPDATE users SET email = pending_email, pending_email = NULL, updated_at = now()
WHERE id = sqlc.arg('id') AND deleted_at IS NULL AND pending_email = sqlc.arg('pending_email')
RETURNING *;

-- name: DeleteAccount :one
-- Everything that happens at the moment of deletion, in one statement, and
-- only if the confirmation code is still there to be used up:
--   the profile is wiped and the email freed, so the person can sign up
--   again (the row stays, anonymised, for receipts the law asks us to keep);
--   saved cards, follows, blocks, saved events, ratings, reminders, door-staff places and
--   notifications (theirs, and others' about them) and their assistant
--   conversation go, their messages
--   are unsent, and their feed posts, comments and likes go (follows and
--   saves through their triggers, so everyone else's counts stay right);
--   every session ends and loses its push token;
--   any other codes for the address are dropped.
WITH code AS (
    DELETE FROM email_codes c
    WHERE c.email = sqlc.arg('email')::citext AND c.purpose = 'account_delete' AND c.code_hash = sqlc.arg('code_hash')
    RETURNING 1
), wiped AS (
    UPDATE users SET
        full_name = 'Deleted user',
        email = 'deleted+' || users.id::text || '@deleted.vera.invalid',
        handle = NULL, avatar_url = '', bio = '', title = '', city = '',
        phone_encrypted = NULL, pending_email = NULL, marketing_opt_in = false,
        preferred_categories = '{}', share_activity = false,
        deleted_at = now(), purge_after = now() + interval '30 days', updated_at = now()
    WHERE users.id = sqlc.arg('id') AND users.deleted_at IS NULL AND EXISTS (SELECT 1 FROM code)
    RETURNING users.id
), uncarded AS (
    DELETE FROM saved_cards sc USING wiped WHERE sc.user_id = wiped.id
), unfollowed AS (
    DELETE FROM follows f USING wiped WHERE f.follower_id = wiped.id OR f.following_id = wiped.id
), unblocked AS (
    DELETE FROM blocks b USING wiped WHERE b.blocker_id = wiped.id OR b.blocked_id = wiped.id
), ended AS (
    UPDATE sessions s SET revoked_at = now(), revoked_reason = 'account_deleted',
        push_token_encrypted = NULL, push_token_hash = NULL, push_registered_at = NULL
    FROM wiped WHERE s.user_id = wiped.id AND s.revoked_at IS NULL
    RETURNING s.id
), unsaved AS (
    DELETE FROM saved_events se USING wiped WHERE se.user_id = wiped.id
), unstaffed AS (
    DELETE FROM event_staff es USING wiped WHERE es.user_id = wiped.id
), unrated AS (
    DELETE FROM event_ratings er USING wiped WHERE er.user_id = wiped.id
), unreminded AS (
    DELETE FROM event_reminders rm USING wiped WHERE rm.user_id = wiped.id
), other_codes AS (
    DELETE FROM email_codes e USING wiped WHERE e.email = sqlc.arg('email')::citext AND e.purpose <> 'account_delete'
), unnotified AS (
    -- Their inbox, and everyone else's notifications about them (whose
    -- titles carry their name).
    DELETE FROM notifications n USING wiped WHERE n.user_id = wiped.id OR n.actor_id = wiped.id
), unassisted AS (
    -- Their conversation with the assistant, and its settings.
    DELETE FROM assistant_messages am USING wiped WHERE am.user_id = wiped.id
), unassistant AS (
    DELETE FROM assistant_settings ast USING wiped WHERE ast.user_id = wiped.id
), unsent AS (
    -- What they wrote in conversations is unsent: the words go, a marker stays.
    UPDATE messages m SET body = '', event_id = NULL, reply_to_id = NULL, deleted_at = now()
    FROM wiped WHERE m.sender_id = wiped.id AND m.deleted_at IS NULL
), unposted AS (
    -- Their feed posts go (with their photos, likes and comments).
    DELETE FROM event_posts ep USING wiped WHERE ep.author_id = wiped.id
), uncommented AS (
    DELETE FROM event_post_comments pc USING wiped WHERE pc.author_id = wiped.id RETURNING pc.post_id
), unliked AS (
    DELETE FROM event_post_likes pl USING wiped WHERE pl.user_id = wiped.id RETURNING pl.post_id
), touched AS (
    SELECT x.post_id, sum(x.comments)::integer AS comments, sum(x.likes)::integer AS likes
    FROM (SELECT u.post_id, 1 AS comments, 0 AS likes FROM uncommented u
          UNION ALL SELECT k.post_id, 0, 1 FROM unliked k) x
    GROUP BY x.post_id
), recounted AS (
    -- Other people's posts lose those comments and likes from their counts.
    -- Their own posts are left alone: they're being deleted above.
    UPDATE event_posts p SET
        comment_count = greatest(p.comment_count - t.comments, 0),
        like_count    = greatest(p.like_count - t.likes, 0)
    FROM touched t, wiped
    WHERE p.id = t.post_id AND p.author_id IS DISTINCT FROM wiped.id
)
SELECT EXISTS (SELECT 1 FROM wiped) AS deleted, ARRAY(SELECT id FROM ended)::uuid[] AS ended_sessions;

-- name: MovePushToken :exec
-- One session per device token: a phone that signs in again moves its token
-- to the new session, and the old one stops getting pushes.
UPDATE sessions SET push_token_encrypted = NULL, push_token_hash = NULL, push_registered_at = NULL
WHERE push_token_hash = sqlc.arg('token_hash') AND id <> sqlc.arg('session_id');

-- name: SetPushToken :execrows
UPDATE sessions s SET
    push_token_encrypted = sqlc.arg('token_encrypted'),
    push_token_hash      = sqlc.arg('token_hash'),
    push_registered_at   = now()
WHERE s.id = sqlc.arg('session_id') AND s.user_id = sqlc.arg('user_id') AND s.revoked_at IS NULL;

-- name: ClearPushToken :exec
UPDATE sessions SET push_token_encrypted = NULL, push_token_hash = NULL, push_registered_at = NULL
WHERE id = sqlc.arg('session_id') AND user_id = sqlc.arg('user_id');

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

-- Ending a session also drops its push token: a signed-out phone gets no pushes.

-- name: RevokeSession :execrows
-- Scoped to the owner: another person's session id matches nothing.
UPDATE sessions SET revoked_at = now(), revoked_reason = sqlc.arg('reason'),
    push_token_encrypted = NULL, push_token_hash = NULL, push_registered_at = NULL
WHERE id = sqlc.arg('id') AND user_id = sqlc.arg('user_id') AND revoked_at IS NULL;

-- name: RevokeSessionByRefreshHash :one
UPDATE sessions SET revoked_at = now(), revoked_reason = 'signed_out',
    push_token_encrypted = NULL, push_token_hash = NULL, push_registered_at = NULL
WHERE refresh_hash = $1 AND revoked_at IS NULL
RETURNING id, user_id;

-- name: RevokeOtherSessions :many
UPDATE sessions SET revoked_at = now(), revoked_reason = sqlc.arg('reason'),
    push_token_encrypted = NULL, push_token_hash = NULL, push_registered_at = NULL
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
