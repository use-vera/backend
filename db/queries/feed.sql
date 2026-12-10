-- An event's feed: posts from its last 14 days. Anyone signed in can read
-- the feed of a published event (its host, of a draft too); posting, liking
-- and commenting are for insiders (see event_insider). Posts and comments
-- by someone the viewer blocked, or who blocked the viewer, are hidden.

-- name: FeedAccess :one
SELECT e.id, e.name, e.organizer_id,
    (e.status <> 'draft' OR e.organizer_id = sqlc.arg('viewer_id')::uuid)::boolean AS can_view,
    event_insider(e.id, sqlc.arg('viewer_id')::uuid)::boolean AS can_post,
    -- A post this person already made with this client id: a retry.
    COALESCE((SELECT p.id::text FROM event_posts p
              WHERE p.author_id = sqlc.arg('viewer_id')::uuid AND p.event_id = e.id
                AND p.client_id = nullif(sqlc.arg('client_id')::text, '')), '')::text AS earlier_post_id
FROM events e WHERE e.id = sqlc.arg('event_id')::uuid;

-- name: FeedPosts :many
-- A page of posts newest first, or just one (post_id), with the author,
-- the media in order, counts, and whether the viewer liked each.
SELECT
    p.id, p.event_id, e.name AS event_name, p.author_id, p.caption, p.like_count, p.comment_count, p.created_at, p.edited_at,
    a.full_name AS author_full_name, a.handle AS author_handle, a.avatar_url AS author_avatar_url,
    EXISTS (SELECT 1 FROM event_post_likes l WHERE l.post_id = p.id AND l.user_id = sqlc.arg('viewer_id')::uuid) AS liked,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('kind', m.kind, 'url', m.url, 'width', m.width, 'height', m.height, 'durationMs', m.duration_ms) ORDER BY m.position)
              FROM event_post_media m WHERE m.post_id = p.id), '[]')::jsonb AS media
FROM event_posts p
JOIN events e ON e.id = p.event_id AND (e.status <> 'draft' OR e.organizer_id = sqlc.arg('viewer_id')::uuid)
LEFT JOIN users a ON a.id = p.author_id
WHERE p.created_at > now() - interval '14 days'
  AND (sqlc.narg('post_id')::uuid IS NOT NULL OR p.event_id = sqlc.narg('event_id')::uuid)
  AND (sqlc.narg('post_id')::uuid IS NULL OR p.id = sqlc.narg('post_id')::uuid)
  AND (p.author_id IS NULL OR NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE (b.blocker_id = p.author_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
         OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = p.author_id)))
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (p.created_at, p.id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY p.created_at DESC, p.id DESC
LIMIT sqlc.arg('row_limit');

-- name: PersonPosts :many
-- A person's posts (authored), or the posts on events they host (hosted),
-- newest first, across events the viewer can see. Same columns as
-- FeedPosts, so both read the same way.
SELECT
    p.id, p.event_id, e.name AS event_name, p.author_id, p.caption, p.like_count, p.comment_count, p.created_at, p.edited_at,
    a.full_name AS author_full_name, a.handle AS author_handle, a.avatar_url AS author_avatar_url,
    EXISTS (SELECT 1 FROM event_post_likes l WHERE l.post_id = p.id AND l.user_id = sqlc.arg('viewer_id')::uuid) AS liked,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('kind', m.kind, 'url', m.url, 'width', m.width, 'height', m.height, 'durationMs', m.duration_ms) ORDER BY m.position)
              FROM event_post_media m WHERE m.post_id = p.id), '[]')::jsonb AS media
FROM event_posts p
JOIN events e ON e.id = p.event_id AND (e.status <> 'draft' OR e.organizer_id = sqlc.arg('viewer_id')::uuid)
LEFT JOIN users a ON a.id = p.author_id
WHERE p.created_at > now() - interval '14 days'
  AND CASE WHEN sqlc.arg('hosted')::boolean THEN e.organizer_id = sqlc.arg('person_id')::uuid
           ELSE p.author_id = sqlc.arg('person_id')::uuid END
  AND (p.author_id IS NULL OR NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE (b.blocker_id = p.author_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
         OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = p.author_id)))
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (p.created_at, p.id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY p.created_at DESC, p.id DESC
LIMIT sqlc.arg('row_limit');

-- name: CreatePost :one
-- Posts for an insider, with its media, in one statement. A retry with the
-- same client id returns the first post.
WITH access AS (
    SELECT sqlc.arg('event_id')::uuid AS event_id WHERE event_insider(sqlc.arg('event_id')::uuid, sqlc.arg('author_id')::uuid)
), inserted AS (
    INSERT INTO event_posts (event_id, author_id, caption, client_id)
    SELECT a.event_id, sqlc.arg('author_id')::uuid, sqlc.arg('caption')::text, nullif(sqlc.arg('client_id')::text, '')
    FROM access a
    ON CONFLICT (author_id, client_id) WHERE client_id IS NOT NULL DO NOTHING
    RETURNING id
), media AS (
    INSERT INTO event_post_media (post_id, position, upload_id, kind, url, width, height, duration_ms)
    SELECT i.id, m.position, m.upload_id, m.kind, m.url, m.width, m.height, m.duration_ms
    FROM inserted i, jsonb_to_recordset(sqlc.arg('media')::jsonb)
        AS m (position integer, upload_id uuid, kind text, url text, width integer, height integer, duration_ms integer)
), earlier AS (
    SELECT p.id FROM event_posts p
    WHERE p.author_id = sqlc.arg('author_id')::uuid AND p.client_id = nullif(sqlc.arg('client_id')::text, '')
      AND p.event_id = sqlc.arg('event_id')::uuid AND NOT EXISTS (SELECT 1 FROM inserted)
)
SELECT
    EXISTS (SELECT 1 FROM access) AS allowed,
    COALESCE((SELECT id::text FROM inserted), (SELECT id::text FROM earlier), '')::text AS post_id,
    EXISTS (SELECT 1 FROM earlier) AS repeated;

-- name: EditPost :one
-- The author changes the caption. A post with no photos keeps some words.
UPDATE event_posts p SET caption = sqlc.arg('caption')::text, edited_at = now()
WHERE p.id = sqlc.arg('post_id')::uuid AND p.author_id = sqlc.arg('author_id')::uuid
  AND p.created_at > now() - interval '14 days'
  AND (sqlc.arg('caption')::text <> '' OR EXISTS (SELECT 1 FROM event_post_media m WHERE m.post_id = p.id))
RETURNING p.id, p.event_id;

-- name: DeletePost :one
-- By its author, or the event's host.
DELETE FROM event_posts p USING events e
WHERE p.id = sqlc.arg('post_id')::uuid AND e.id = p.event_id
  AND (p.author_id = sqlc.arg('viewer_id')::uuid OR e.organizer_id = sqlc.arg('viewer_id')::uuid)
RETURNING p.event_id;

-- name: SetLike :one
-- Likes or unlikes a visible post, for an insider. Liking twice, or
-- unliking something not liked, changes nothing.
WITH post AS (
    SELECT p.id FROM event_posts p
    WHERE p.id = sqlc.arg('post_id')::uuid AND p.created_at > now() - interval '14 days'
      AND event_insider(p.event_id, sqlc.arg('viewer_id')::uuid)
      AND (p.author_id IS NULL OR NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = p.author_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
             OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = p.author_id)))
), liked AS (
    INSERT INTO event_post_likes (post_id, user_id)
    SELECT id, sqlc.arg('viewer_id')::uuid FROM post WHERE sqlc.arg('like')::boolean
    ON CONFLICT DO NOTHING
    RETURNING post_id
), unliked AS (
    DELETE FROM event_post_likes l USING post
    WHERE l.post_id = post.id AND l.user_id = sqlc.arg('viewer_id')::uuid AND NOT sqlc.arg('like')::boolean
    RETURNING l.post_id
), counted AS (
    UPDATE event_posts p
    SET like_count = p.like_count + (SELECT count(*) FROM liked) - (SELECT count(*) FROM unliked)
    FROM post WHERE p.id = post.id
    RETURNING p.like_count
)
SELECT EXISTS (SELECT 1 FROM post) AS found,
    COALESCE((SELECT like_count FROM counted), 0)::integer AS like_count;

-- name: Comments :many
-- A post's comments oldest first, a page at a time.
SELECT c.id, c.post_id, c.author_id, c.body, c.created_at,
    a.full_name AS author_full_name, a.handle AS author_handle, a.avatar_url AS author_avatar_url
FROM event_post_comments c
LEFT JOIN users a ON a.id = c.author_id
WHERE c.post_id = sqlc.arg('post_id')::uuid
  AND (sqlc.narg('comment_id')::uuid IS NULL OR c.id = sqlc.narg('comment_id')::uuid)
  AND (c.author_id IS NULL OR NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE (b.blocker_id = c.author_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
         OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = c.author_id)))
  AND (sqlc.narg('after_at')::timestamptz IS NULL
       OR (c.created_at, c.id) > (sqlc.narg('after_at')::timestamptz, sqlc.narg('after_id')::uuid))
ORDER BY c.created_at, c.id
LIMIT sqlc.arg('row_limit');

-- name: CreateComment :one
-- Comments on a visible post, for an insider, and counts it. Returns who
-- wrote the post and the event, to tell them.
WITH post AS (
    SELECT p.id, p.author_id, p.event_id FROM event_posts p
    WHERE p.id = sqlc.arg('post_id')::uuid AND p.created_at > now() - interval '14 days'
      AND event_insider(p.event_id, sqlc.arg('author_id')::uuid)
      AND (p.author_id IS NULL OR NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = p.author_id AND b.blocked_id = sqlc.arg('author_id')::uuid)
             OR (b.blocker_id = sqlc.arg('author_id')::uuid AND b.blocked_id = p.author_id)))
), inserted AS (
    INSERT INTO event_post_comments (post_id, author_id, body)
    SELECT id, sqlc.arg('author_id')::uuid, sqlc.arg('body')::text FROM post
    RETURNING id
), counted AS (
    UPDATE event_posts p SET comment_count = p.comment_count + 1 FROM inserted, post WHERE p.id = post.id
)
SELECT COALESCE((SELECT id::text FROM inserted), '')::text AS comment_id,
    COALESCE((SELECT author_id::text FROM post), '')::text AS post_author_id,
    COALESCE((SELECT event_id::text FROM post), '')::text AS event_id,
    COALESCE((SELECT e.name FROM post JOIN events e ON e.id = post.event_id), '')::text AS event_name;

-- name: DeleteComment :one
-- By its author, the post's author, or the event's host.
WITH target AS (
    SELECT c.id, c.post_id, p.event_id FROM event_post_comments c
    JOIN event_posts p ON p.id = c.post_id
    JOIN events e ON e.id = p.event_id
    WHERE c.id = sqlc.arg('comment_id')::uuid AND c.post_id = sqlc.arg('post_id')::uuid
      AND (c.author_id = sqlc.arg('viewer_id')::uuid OR p.author_id = sqlc.arg('viewer_id')::uuid OR e.organizer_id = sqlc.arg('viewer_id')::uuid)
), gone AS (
    DELETE FROM event_post_comments c USING target t WHERE c.id = t.id RETURNING c.post_id
), counted AS (
    UPDATE event_posts p SET comment_count = greatest(p.comment_count - 1, 0) FROM gone WHERE p.id = gone.post_id
)
SELECT t.event_id FROM target t WHERE EXISTS (SELECT 1 FROM gone);

-- name: DeleteOldPosts :execrows
-- Posts go 14 days after they're made, a batch at a time.
DELETE FROM event_posts
WHERE id IN (SELECT old.id FROM event_posts old WHERE old.created_at < now() - interval '14 days' LIMIT 1000);

