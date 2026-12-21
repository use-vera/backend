-- name: InsertNotifications :many
-- Adds a batch in one round trip. A row is skipped when its person is gone,
-- when the person and the actor have blocked each other either way, or when
-- its dedupe key was already used for that person.
INSERT INTO notifications (user_id, kind, topic, title, body, data, actor_id, event_id, dedupe_key, in_inbox)
SELECT n.user_id, n.kind, nullif(n.topic, ''), n.title, n.body, coalesce(n.data, '{}'), n.actor_id, n.event_id, nullif(n.dedupe_key, ''), coalesce(n.in_inbox, true)
FROM jsonb_to_recordset(sqlc.arg('batch')::jsonb) AS n (
    user_id uuid, kind text, topic text, title text, body text, data jsonb,
    actor_id uuid, event_id uuid, dedupe_key text, in_inbox boolean)
JOIN users u ON u.id = n.user_id AND u.deleted_at IS NULL
WHERE n.actor_id IS NULL OR NOT EXISTS (
    SELECT 1 FROM blocks b
    WHERE (b.blocker_id = n.user_id AND b.blocked_id = n.actor_id)
       OR (b.blocker_id = n.actor_id AND b.blocked_id = n.user_id))
ON CONFLICT (user_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING
RETURNING id, user_id, kind, title, body, data, actor_id, event_id, created_at, in_inbox;

-- name: Inbox :many
-- One page of the inbox, newest first, with who did it and how many are unread.
SELECT
    n.id, n.kind, n.title, n.body, n.data, n.event_id, n.created_at, n.read_at,
    a.id AS actor_id, a.full_name AS actor_full_name, a.handle AS actor_handle, a.avatar_url AS actor_avatar_url,
    (SELECT count(*) FROM notifications c WHERE c.user_id = sqlc.arg('user_id') AND c.read_at IS NULL AND c.in_inbox)::integer AS unread_count
FROM notifications n
LEFT JOIN users a ON a.id = n.actor_id AND a.deleted_at IS NULL
WHERE n.user_id = sqlc.arg('user_id') AND n.in_inbox
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (n.created_at, n.id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY n.created_at DESC, n.id DESC
LIMIT sqlc.arg('row_limit');

-- name: UnreadCount :one
SELECT count(*)::integer FROM notifications WHERE user_id = $1 AND read_at IS NULL AND in_inbox;

-- name: MarkRead :execrows
UPDATE notifications SET read_at = now()
WHERE id = sqlc.arg('id') AND user_id = sqlc.arg('user_id') AND read_at IS NULL AND in_inbox;

-- name: MarkAllRead :execrows
UPDATE notifications SET read_at = now() WHERE user_id = sqlc.arg('user_id') AND read_at IS NULL AND in_inbox;

-- name: PushTargets :many
-- Every phone that should get a push for these notifications: live
-- sessions with a token, whose owner hasn't turned the topic off. The
-- badge is the owner's unread inbox plus conversations with unread messages.
SELECT
    n.id AS notification_id, n.kind, n.title, n.body, n.data, n.event_id,
    s.id AS session_id, s.push_token_encrypted::text AS token_encrypted,
    ((SELECT count(*) FROM notifications c WHERE c.user_id = n.user_id AND c.read_at IS NULL AND c.in_inbox)
     + (SELECT count(*) FROM conversation_members cm WHERE cm.user_id = n.user_id AND cm.left_at IS NULL AND cm.unread_count > 0))::integer AS badge
FROM notifications n
JOIN users u ON u.id = n.user_id AND u.deleted_at IS NULL
JOIN sessions s ON s.user_id = n.user_id
    AND s.revoked_at IS NULL AND s.expires_at > now() AND s.push_token_encrypted IS NOT NULL
WHERE n.id = ANY (sqlc.arg('ids')::uuid[])
  -- Not phones it already reached on an earlier try.
  AND NOT EXISTS (SELECT 1 FROM notification_pushes p WHERE p.notification_id = n.id AND p.session_id = s.id)
  AND CASE n.topic
        WHEN 'reminders'  THEN u.push_reminders
        WHEN 'resale'     THEN u.push_resale
        WHEN 'event_chat' THEN u.push_event_chat
        WHEN 'social'     THEN u.push_social
        WHEN 'watches'    THEN u.push_watches
        WHEN 'hosts'      THEN u.push_hosts
        ELSE true
      END
ORDER BY n.created_at, s.id;

-- name: RecordPushes :exec
-- The phones one batch reached, so a retry skips them.
INSERT INTO notification_pushes (notification_id, session_id)
SELECT p.notification_id, p.session_id
FROM jsonb_to_recordset(sqlc.arg('reached')::jsonb) AS p (notification_id uuid, session_id uuid)
ON CONFLICT DO NOTHING;

-- name: ForgetPushTokens :exec
-- Expo said these phones no longer take pushes.
UPDATE sessions SET push_token_encrypted = NULL, push_token_hash = NULL, push_registered_at = NULL
WHERE id = ANY (sqlc.arg('session_ids')::uuid[]);

-- name: DeleteOldNotifications :execrows
DELETE FROM notifications
-- Push-only ones (messages) go much sooner: they were never in the inbox.
WHERE id IN (SELECT old.id FROM notifications old
             WHERE old.created_at < sqlc.arg('before')::timestamptz
                OR (NOT old.in_inbox AND old.created_at < sqlc.arg('push_only_before')::timestamptz)
             LIMIT 5000);

-- name: DueReminders :many
-- Reminders whose moment has passed in the last 15 minutes, for dates that
-- haven't started, for people holding a live ticket. Someone with no saved
-- choice gets the default (a day, 3 hours and 30 minutes before).
SELECT DISTINCT ON (t.holder_id, d.id, o.offset_minutes)
    t.holder_id AS user_id, e.id AS event_id, e.name AS event_name, d.id AS date_id,
    d.starts_at, e.timezone, o.offset_minutes::integer AS offset_minutes
FROM tickets t
JOIN event_occurrences d ON d.id = t.date_id AND d.status = 'scheduled'
JOIN events e ON e.id = t.event_id AND e.status = 'published'
LEFT JOIN event_reminders r ON r.event_id = e.id AND r.user_id = t.holder_id
CROSS JOIN LATERAL unnest(coalesce(r.offsets_minutes, '{1440,180,30}'::integer[])) AS o (offset_minutes)
WHERE t.status = 'valid'
  AND coalesce(r.enabled, true)
  AND d.starts_at > now()
  AND d.starts_at - make_interval(mins => o.offset_minutes) <= now()
  AND d.starts_at - make_interval(mins => o.offset_minutes) > now() - interval '15 minutes'
  AND d.starts_at < now() + interval '15 days'
ORDER BY t.holder_id, d.id, o.offset_minutes;
