-- name: StartDirect :one
-- The one conversation between two people, made the first time either
-- opens it. Never with yourself, a deleted account, or across a block.
WITH target AS (
    SELECT u.id FROM users u
    WHERE u.id = sqlc.arg('target_id')::uuid AND u.deleted_at IS NULL AND u.id <> sqlc.arg('viewer_id')::uuid
      AND NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = u.id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
             OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = u.id))
), convo AS (
    INSERT INTO conversations (kind, direct_key, created_by)
    SELECT 'direct',
        least(sqlc.arg('viewer_id')::uuid::text, t.id::text) || ':' || greatest(sqlc.arg('viewer_id')::uuid::text, t.id::text),
        sqlc.arg('viewer_id')::uuid
    FROM target t
    -- A no-op update, so the existing conversation's id comes back.
    ON CONFLICT (direct_key) DO UPDATE SET direct_key = EXCLUDED.direct_key
    RETURNING id
), joined AS (
    INSERT INTO conversation_members (conversation_id, user_id)
    SELECT c.id, member FROM convo c, target t, unnest(ARRAY[sqlc.arg('viewer_id')::uuid, t.id]) AS member
    ON CONFLICT DO NOTHING
)
SELECT COALESCE((SELECT id::text FROM convo), '')::text AS conversation_id;

-- name: ConversationHeader :one
-- The top of a conversation screen, for a member: the other person (in a
-- direct conversation), whether you can still write, and where you're up to.
SELECT
    c.id, c.kind, c.title, c.created_at,
    me.unread_count, me.muted, me.last_read_at,
    o.id AS other_id, o.full_name AS other_full_name, o.handle AS other_handle, o.avatar_url AS other_avatar_url,
    (o.deleted_at IS NOT NULL)::boolean AS other_deleted,
    (c.kind = 'direct' AND (o.deleted_at IS NOT NULL OR EXISTS (
        SELECT 1 FROM blocks b
        WHERE (b.blocker_id = o.id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
           OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = o.id))))::boolean AS closed
FROM conversations c
JOIN conversation_members me ON me.conversation_id = c.id AND me.user_id = sqlc.arg('viewer_id')::uuid AND me.left_at IS NULL
LEFT JOIN conversation_members om ON c.kind = 'direct' AND om.conversation_id = c.id AND om.user_id <> sqlc.arg('viewer_id')::uuid
LEFT JOIN users o ON o.id = om.user_id
WHERE c.id = sqlc.arg('conversation_id')::uuid;

-- name: MessagesPage :many
-- Newest first, with who sent each, what it replies to, and the event card.
SELECT
    m.id, m.conversation_id, m.sender_id, m.body, m.event_id, m.reply_to_id, m.client_id,
    m.created_at, m.edited_at, m.deleted_at,
    s.full_name AS sender_full_name, s.handle AS sender_handle, s.avatar_url AS sender_avatar_url,
    COALESCE(left(r.body, 140), '')::text AS reply_body, r.deleted_at AS reply_deleted_at, rs.full_name AS reply_sender_name,
    e.name AS event_name, e.image_url AS event_image_url, e.starts_at AS event_starts_at
FROM messages m
LEFT JOIN users s ON s.id = m.sender_id
LEFT JOIN messages r ON r.id = m.reply_to_id
LEFT JOIN users rs ON rs.id = r.sender_id
LEFT JOIN events e ON e.id = m.event_id AND e.status <> 'draft'
WHERE m.conversation_id = sqlc.arg('conversation_id')::uuid
  AND (sqlc.narg('message_id')::uuid IS NULL OR m.id = sqlc.narg('message_id')::uuid)
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (m.created_at, m.id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY m.created_at DESC, m.id DESC
LIMIT sqlc.arg('row_limit');

-- name: SendMessage :one
-- Posts a message in one statement: only by a member, never into a direct
-- conversation closed by a block or a deleted account; the reply must be
-- in this conversation and a shared event must be published. The list
-- order and everyone else's unread count move with it. A send retried
-- with the same client id returns the first message and changes nothing.
WITH me AS (
    SELECT c.id, c.kind FROM conversation_members cm JOIN conversations c ON c.id = cm.conversation_id
    WHERE cm.conversation_id = sqlc.arg('conversation_id')::uuid AND cm.user_id = sqlc.arg('sender_id')::uuid AND cm.left_at IS NULL
), closed AS (
    SELECT 1 FROM me
    JOIN conversation_members other ON other.conversation_id = me.id AND other.user_id <> sqlc.arg('sender_id')::uuid
    JOIN users ou ON ou.id = other.user_id
    WHERE me.kind = 'direct' AND (ou.deleted_at IS NOT NULL OR EXISTS (
        SELECT 1 FROM blocks b
        WHERE (b.blocker_id = other.user_id AND b.blocked_id = sqlc.arg('sender_id')::uuid)
           OR (b.blocker_id = sqlc.arg('sender_id')::uuid AND b.blocked_id = other.user_id)))
), checks AS (
    SELECT
        (sqlc.narg('reply_to_id')::uuid IS NULL OR EXISTS (
            SELECT 1 FROM messages r WHERE r.id = sqlc.narg('reply_to_id')::uuid AND r.conversation_id = sqlc.arg('conversation_id')::uuid)) AS reply_ok,
        (sqlc.narg('event_id')::uuid IS NULL OR EXISTS (
            SELECT 1 FROM events e WHERE e.id = sqlc.narg('event_id')::uuid AND e.status = 'published')) AS event_ok
), inserted AS (
    INSERT INTO messages (conversation_id, sender_id, body, event_id, reply_to_id, client_id)
    SELECT me.id, sqlc.arg('sender_id')::uuid, sqlc.arg('body')::text, sqlc.narg('event_id')::uuid,
        sqlc.narg('reply_to_id')::uuid, nullif(sqlc.arg('client_id')::text, '')
    FROM me, checks
    WHERE NOT EXISTS (SELECT 1 FROM closed) AND checks.reply_ok AND checks.event_ok
    ON CONFLICT (sender_id, client_id) WHERE client_id IS NOT NULL DO NOTHING
    RETURNING id, created_at
), earlier AS (
    SELECT m.id FROM messages m
    WHERE m.sender_id = sqlc.arg('sender_id')::uuid AND m.client_id = nullif(sqlc.arg('client_id')::text, '')
      AND m.conversation_id = sqlc.arg('conversation_id')::uuid AND NOT EXISTS (SELECT 1 FROM inserted)
), latest AS (
    UPDATE conversations c SET last_message_id = i.id FROM inserted i WHERE c.id = sqlc.arg('conversation_id')::uuid
), moved AS (
    UPDATE conversation_members cm SET
        sort_at      = i.created_at,
        unread_count = CASE WHEN cm.user_id = sqlc.arg('sender_id')::uuid THEN 0 ELSE cm.unread_count + 1 END,
        last_read_at = CASE WHEN cm.user_id = sqlc.arg('sender_id')::uuid THEN i.created_at ELSE cm.last_read_at END
    FROM inserted i
    WHERE cm.conversation_id = sqlc.arg('conversation_id')::uuid AND cm.left_at IS NULL
    RETURNING cm.user_id, cm.muted, cm.unread_count
)
SELECT
    EXISTS (SELECT 1 FROM me) AS member,
    NOT EXISTS (SELECT 1 FROM closed) AS open,
    COALESCE((SELECT reply_ok FROM checks), false)::boolean AS reply_ok,
    COALESCE((SELECT event_ok FROM checks), false)::boolean AS event_ok,
    COALESCE((SELECT id::text FROM inserted), (SELECT id::text FROM earlier), '')::text AS message_id,
    EXISTS (SELECT 1 FROM earlier) AS repeated,
    -- Everyone else, for the push (unless muted) and their new unread count.
    ARRAY(SELECT user_id FROM moved WHERE user_id <> sqlc.arg('sender_id')::uuid ORDER BY user_id)::uuid[] AS recipient_ids,
    ARRAY(SELECT muted FROM moved WHERE user_id <> sqlc.arg('sender_id')::uuid ORDER BY user_id)::boolean[] AS recipient_muted,
    ARRAY(SELECT unread_count FROM moved WHERE user_id <> sqlc.arg('sender_id')::uuid ORDER BY user_id)::integer[] AS recipient_unread;

-- name: EditMessage :one
-- Only the sender, only text, and never once unsent.
UPDATE messages m SET body = sqlc.arg('body')::text, edited_at = now()
WHERE m.id = sqlc.arg('message_id')::uuid AND m.conversation_id = sqlc.arg('conversation_id')::uuid
  AND m.sender_id = sqlc.arg('sender_id')::uuid AND m.deleted_at IS NULL AND m.body <> ''
RETURNING m.id;

-- name: UnsendMessage :one
-- Only the sender. What it said, and what it pointed at, are cleared.
-- Unsending twice is fine.
UPDATE messages m SET body = '', event_id = NULL, reply_to_id = NULL,
    deleted_at = COALESCE(m.deleted_at, now())
WHERE m.id = sqlc.arg('message_id')::uuid AND m.conversation_id = sqlc.arg('conversation_id')::uuid
  AND m.sender_id = sqlc.arg('sender_id')::uuid
RETURNING m.id;

-- name: MarkConversationRead :one
UPDATE conversation_members SET unread_count = 0, last_read_at = now()
WHERE conversation_id = sqlc.arg('conversation_id')::uuid AND user_id = sqlc.arg('user_id')::uuid AND left_at IS NULL
RETURNING last_read_at;

-- name: SetMuted :execrows
UPDATE conversation_members SET muted = sqlc.arg('muted')::boolean
WHERE conversation_id = sqlc.arg('conversation_id')::uuid AND user_id = sqlc.arg('user_id')::uuid AND left_at IS NULL;

-- name: ListConversations :many
-- Someone's conversations, most recent first: the other person or the
-- group's title, the last message, and their unread count. The search
-- matches the other person's name or handle, or the group's title.
SELECT
    c.id, c.kind, c.title, cm.sort_at, cm.unread_count, cm.muted,
    o.id AS other_id, o.full_name AS other_full_name, o.handle AS other_handle, o.avatar_url AS other_avatar_url,
    lm.id AS last_message_id, COALESCE(left(lm.body, 120), '')::text AS last_body, lm.event_id AS last_event_id,
    lm.sender_id AS last_sender_id, lm.created_at AS last_at, lm.deleted_at AS last_deleted_at,
    (SELECT count(*) FROM conversation_members u
        WHERE u.user_id = sqlc.arg('viewer_id')::uuid AND u.left_at IS NULL AND u.unread_count > 0)::integer AS unread_conversations
FROM conversation_members cm
JOIN conversations c ON c.id = cm.conversation_id
LEFT JOIN conversation_members om ON c.kind = 'direct' AND om.conversation_id = c.id AND om.user_id <> sqlc.arg('viewer_id')::uuid
LEFT JOIN users o ON o.id = om.user_id
LEFT JOIN messages lm ON lm.id = c.last_message_id
WHERE cm.user_id = sqlc.arg('viewer_id')::uuid AND cm.left_at IS NULL
  -- A direct conversation shows once something has been said in it.
  AND (c.kind <> 'direct' OR c.last_message_id IS NOT NULL)
  AND (sqlc.arg('search')::text = ''
       OR o.full_name ILIKE '%' || sqlc.arg('search')::text || '%'
       OR o.handle ILIKE '%' || sqlc.arg('search')::text || '%'
       OR c.title ILIKE '%' || sqlc.arg('search')::text || '%')
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (cm.sort_at, cm.conversation_id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY cm.sort_at DESC, cm.conversation_id DESC
LIMIT sqlc.arg('row_limit');

-- name: UnreadSummary :one
SELECT
    count(*) FILTER (WHERE unread_count > 0)::integer AS conversations,
    COALESCE(sum(unread_count), 0)::integer AS messages
FROM conversation_members
WHERE user_id = sqlc.arg('user_id')::uuid AND left_at IS NULL;

-- name: IsMember :one
SELECT EXISTS (
    SELECT 1 FROM conversation_members
    WHERE conversation_id = sqlc.arg('conversation_id')::uuid AND user_id = sqlc.arg('user_id')::uuid AND left_at IS NULL
);

-- name: SenderName :one
SELECT full_name FROM users WHERE id = $1;

-- name: MessageByClientID :one
-- A send whose client id lost a race with an identical retry: in a fresh
-- statement the winner's message is visible.
SELECT id, conversation_id FROM messages
WHERE sender_id = sqlc.arg('sender_id')::uuid AND client_id = sqlc.arg('client_id')::text;
