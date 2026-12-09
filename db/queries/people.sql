-- name: GetProfile :one
-- The whole profile header in one round trip: who they are, how the viewer
-- relates to them, the counts and up to three mutual followers. Someone who
-- has blocked the viewer doesn't exist for them, here and in every query below.
SELECT
    u.id, u.full_name, u.handle, u.avatar_url, u.bio, u.title, u.city,
    u.share_activity, u.preferred_categories, u.followers_count, u.following_count,
    EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = sqlc.arg('viewer_id') AND f.following_id = u.id) AS is_following,
    EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = u.id AND f.following_id = sqlc.arg('viewer_id')) AS follows_you,
    EXISTS (SELECT 1 FROM blocks b WHERE b.blocker_id = sqlc.arg('viewer_id') AND b.blocked_id = u.id) AS blocked_by_you,
    (SELECT count(*) FROM follows theirs
        JOIN follows mine ON mine.follower_id = sqlc.arg('viewer_id') AND mine.following_id = theirs.follower_id
        WHERE theirs.following_id = u.id)::integer AS mutual_count,
    ARRAY(SELECT m.full_name FROM follows theirs
        JOIN follows mine ON mine.follower_id = sqlc.arg('viewer_id') AND mine.following_id = theirs.follower_id
        JOIN users m ON m.id = theirs.follower_id
        WHERE theirs.following_id = u.id
        ORDER BY theirs.created_at DESC
        LIMIT 3)::text[] AS mutual_names
FROM users u
WHERE u.deleted_at IS NULL
  AND (u.id = sqlc.narg('id')::uuid OR u.handle = sqlc.narg('handle')::citext)
  AND NOT EXISTS (SELECT 1 FROM blocks b WHERE b.blocker_id = u.id AND b.blocked_id = sqlc.arg('viewer_id'));

-- name: VisibleTo :one
-- Whether the viewer can see this person at all.
SELECT EXISTS (
    SELECT 1 FROM users u
    WHERE u.id = sqlc.arg('id') AND u.deleted_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM blocks b WHERE b.blocker_id = u.id AND b.blocked_id = sqlc.arg('viewer_id'))
);

-- name: Follow :many
-- Nobody can follow a deleted account, themselves, or across a block.
-- Returns the follower's name when a new follow was made (nothing when
-- they already followed), so the notification is written in the same trip.
WITH added AS (
    INSERT INTO follows (follower_id, following_id)
    SELECT sqlc.arg('viewer_id')::uuid, u.id
    FROM users u
    WHERE u.id = sqlc.arg('target_id') AND u.deleted_at IS NULL AND u.id <> sqlc.arg('viewer_id')::uuid
      AND NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = u.id)
             OR (b.blocker_id = u.id AND b.blocked_id = sqlc.arg('viewer_id')::uuid))
    ON CONFLICT DO NOTHING
    RETURNING follower_id
)
SELECT f.full_name FROM added JOIN users f ON f.id = added.follower_id;

-- name: Unfollow :execrows
DELETE FROM follows WHERE follower_id = sqlc.arg('viewer_id') AND following_id = sqlc.arg('target_id');

-- name: FollowState :one
SELECT
    u.followers_count, u.following_count,
    EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = sqlc.arg('viewer_id') AND f.following_id = u.id) AS is_following
FROM users u
WHERE u.id = sqlc.arg('target_id') AND u.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE (b.blocker_id = sqlc.arg('viewer_id') AND b.blocked_id = u.id)
         OR (b.blocker_id = u.id AND b.blocked_id = sqlc.arg('viewer_id')));

-- name: Block :one
-- Blocking ends following both ways, in the same statement.
WITH target AS (
    SELECT u.id FROM users u
    WHERE u.id = sqlc.arg('target_id') AND u.deleted_at IS NULL AND u.id <> sqlc.arg('viewer_id')::uuid
), blocked AS (
    INSERT INTO blocks (blocker_id, blocked_id)
    SELECT sqlc.arg('viewer_id')::uuid, target.id FROM target
    ON CONFLICT DO NOTHING
), unfollowed AS (
    DELETE FROM follows f USING target
    WHERE (f.follower_id = sqlc.arg('viewer_id')::uuid AND f.following_id = target.id)
       OR (f.follower_id = target.id AND f.following_id = sqlc.arg('viewer_id')::uuid)
)
SELECT EXISTS (SELECT 1 FROM target) AS found;

-- name: Unblock :exec
DELETE FROM blocks WHERE blocker_id = sqlc.arg('viewer_id') AND blocked_id = sqlc.arg('target_id');

-- name: ListBlocked :many
SELECT u.id, u.full_name, u.handle, u.avatar_url, b.created_at AS blocked_at
FROM blocks b JOIN users u ON u.id = b.blocked_id
WHERE b.blocker_id = $1
ORDER BY b.created_at DESC
LIMIT 500;

-- name: ListFollowers :many
-- Newest first, a page at a time from a (followed_at, id) cursor. The
-- pattern, when given, narrows by name or handle across the whole list.
SELECT u.id, u.full_name, u.handle, u.avatar_url, u.title, f.created_at AS followed_at,
    EXISTS (SELECT 1 FROM follows v WHERE v.follower_id = sqlc.arg('viewer_id') AND v.following_id = u.id) AS viewer_follows
FROM follows f JOIN users u ON u.id = f.follower_id
WHERE f.following_id = sqlc.arg('user_id') AND u.deleted_at IS NULL
  -- Nobody either side of a block with the viewer is listed.
  AND NOT EXISTS (SELECT 1 FROM blocks b
                  WHERE (b.blocker_id = u.id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
                     OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = u.id))
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (f.created_at, f.follower_id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
  AND (sqlc.narg('pattern')::text IS NULL
       OR u.full_name ILIKE sqlc.narg('pattern')::text OR u.handle ILIKE sqlc.narg('pattern')::text)
ORDER BY f.created_at DESC, f.follower_id DESC
LIMIT sqlc.arg('row_limit');

-- name: ListFollowing :many
SELECT u.id, u.full_name, u.handle, u.avatar_url, u.title, f.created_at AS followed_at,
    EXISTS (SELECT 1 FROM follows v WHERE v.follower_id = sqlc.arg('viewer_id') AND v.following_id = u.id) AS viewer_follows
FROM follows f JOIN users u ON u.id = f.following_id
WHERE f.follower_id = sqlc.arg('user_id') AND u.deleted_at IS NULL
  -- Nobody either side of a block with the viewer is listed.
  AND NOT EXISTS (SELECT 1 FROM blocks b
                  WHERE (b.blocker_id = u.id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
                     OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = u.id))
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (f.created_at, f.following_id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
  AND (sqlc.narg('pattern')::text IS NULL
       OR u.full_name ILIKE sqlc.narg('pattern')::text OR u.handle ILIKE sqlc.narg('pattern')::text)
ORDER BY f.created_at DESC, f.following_id DESC
LIMIT sqlc.arg('row_limit');

-- name: SearchPeople :many
-- By name or handle, never email. An exact handle comes first, then handles
-- that start with the term, then the closest names.
SELECT u.id, u.full_name, u.handle, u.avatar_url, u.title
FROM users u
WHERE u.deleted_at IS NULL AND u.id <> sqlc.arg('viewer_id')::uuid
  AND (u.full_name ILIKE sqlc.arg('pattern')::text OR u.handle ILIKE sqlc.arg('pattern')::text)
  AND NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = u.id)
         OR (b.blocker_id = u.id AND b.blocked_id = sqlc.arg('viewer_id')::uuid))
ORDER BY
    COALESCE(u.handle = sqlc.arg('term')::citext, false) DESC,
    COALESCE(u.handle ILIKE sqlc.arg('prefix')::text, false) DESC,
    similarity(u.full_name, sqlc.arg('term')::text) DESC,
    u.id
LIMIT sqlc.arg('row_limit');
