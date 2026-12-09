-- name: GetProfile :one
-- The whole profile in one round trip: who they are, how the viewer relates
-- to them, the counts, up to three mutual followers, the events they host,
-- and (when the viewer may see it) where they're going and have been.
-- Someone who has blocked the viewer doesn't exist for them, here and in
-- every query below; events of hosts either side of a block are left out.
WITH person AS (
    SELECT u.*,
        EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = sqlc.arg('viewer_id') AND f.following_id = u.id) AS is_following,
        EXISTS (SELECT 1 FROM blocks b WHERE b.blocker_id = sqlc.arg('viewer_id') AND b.blocked_id = u.id) AS blocked_by_you
    FROM users u
    WHERE u.deleted_at IS NULL
      AND (u.id = sqlc.narg('id')::uuid OR u.handle = sqlc.narg('handle')::citext)
      AND NOT EXISTS (SELECT 1 FROM blocks b WHERE b.blocker_id = u.id AND b.blocked_id = sqlc.arg('viewer_id'))
)
SELECT
    u.id, u.full_name, u.handle, u.avatar_url, u.bio, u.title, u.city,
    u.share_activity, u.preferred_categories, u.followers_count, u.following_count,
    u.is_following,
    EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = u.id AND f.following_id = sqlc.arg('viewer_id')) AS follows_you,
    u.blocked_by_you,
    -- Their upcoming events, each at its next date. Public, but not to
    -- someone the viewer blocked: you see enough to unblock, nothing more.
    COALESCE((SELECT jsonb_agg(c.card ORDER BY c.starts_at) FROM (
        SELECT jsonb_build_object(
            'id', e.id, 'status', e.status, 'name', e.name, 'imageUrl', e.image_url,
            'startsAt', d.starts_at, 'endsAt', d.ends_at, 'dateId', d.id, 'repeats', e.recurrence <> 'none',
            'timezone', e.timezone, 'venueName', v.name, 'address', e.address, 'city', e.city,
            'isPaid', e.is_paid, 'priceFromKobo', e.price_from_kobo, 'currency', e.currency) AS card, d.starts_at
        FROM events e
        JOIN LATERAL (SELECT x.id, x.starts_at, x.ends_at FROM event_occurrences x
                      WHERE x.event_id = e.id AND x.status = 'scheduled' AND x.ends_at > now()
                      ORDER BY x.starts_at LIMIT 1) d ON true
        LEFT JOIN venues v ON v.id = e.venue_id
        WHERE e.organizer_id = u.id AND e.status = 'published' AND NOT u.blocked_by_you
        ORDER BY d.starts_at LIMIT 10) c), '[]')::jsonb AS hosting,
    -- Dates they hold a ticket for, still to come, while the viewer may see it.
    COALESCE((SELECT jsonb_agg(c.card ORDER BY c.starts_at) FROM (
        SELECT DISTINCT ON (d.id) jsonb_build_object(
            'id', e.id, 'status', e.status, 'name', e.name, 'imageUrl', e.image_url,
            'startsAt', d.starts_at, 'endsAt', d.ends_at, 'dateId', d.id, 'repeats', e.recurrence <> 'none',
            'timezone', e.timezone, 'venueName', v.name, 'address', e.address, 'city', e.city,
            'isPaid', e.is_paid, 'priceFromKobo', e.price_from_kobo, 'currency', e.currency) AS card, d.starts_at
        FROM tickets k
        JOIN event_occurrences d ON d.id = k.date_id AND d.status = 'scheduled' AND d.ends_at > now()
        JOIN events e ON e.id = k.event_id AND e.status = 'published'
        LEFT JOIN venues v ON v.id = e.venue_id
        WHERE k.holder_id = u.id AND k.status = 'valid' AND (u.id = sqlc.arg('viewer_id')::uuid OR (u.share_activity AND u.is_following AND NOT u.blocked_by_you))
          AND NOT EXISTS (SELECT 1 FROM blocks b
                  WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
                     OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = e.organizer_id))
        ORDER BY d.id, d.starts_at LIMIT 10) c), '[]')::jsonb AS going,
    -- Dates they were checked in at, newest first.
    COALESCE((SELECT jsonb_agg(c.card ORDER BY c.starts_at DESC) FROM (
        SELECT DISTINCT ON (d.id) jsonb_build_object(
            'id', e.id, 'status', e.status, 'name', e.name, 'imageUrl', e.image_url,
            'startsAt', d.starts_at, 'endsAt', d.ends_at, 'dateId', d.id, 'repeats', e.recurrence <> 'none',
            'timezone', e.timezone, 'venueName', v.name, 'address', e.address, 'city', e.city,
            'isPaid', e.is_paid, 'priceFromKobo', e.price_from_kobo, 'currency', e.currency) AS card, d.starts_at
        FROM tickets k
        JOIN event_occurrences d ON d.id = k.date_id
        JOIN events e ON e.id = k.event_id
        LEFT JOIN venues v ON v.id = e.venue_id
        WHERE k.holder_id = u.id AND k.status = 'used' AND (u.id = sqlc.arg('viewer_id')::uuid OR (u.share_activity AND u.is_following AND NOT u.blocked_by_you))
          AND NOT EXISTS (SELECT 1 FROM blocks b
                  WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
                     OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = e.organizer_id))
        ORDER BY d.id, d.starts_at DESC LIMIT 10) c), '[]')::jsonb AS been_to,
    (CASE WHEN (u.id = sqlc.arg('viewer_id')::uuid OR (u.share_activity AND u.is_following AND NOT u.blocked_by_you)) THEN
        (SELECT count(DISTINCT k.date_id) FROM tickets k WHERE k.holder_id = u.id AND k.status = 'used') ELSE 0 END)::integer AS been_to_count,
    (SELECT count(*) FROM follows theirs
        JOIN follows mine ON mine.follower_id = sqlc.arg('viewer_id') AND mine.following_id = theirs.follower_id
        WHERE theirs.following_id = u.id)::integer AS mutual_count,
    ARRAY(SELECT m.full_name FROM follows theirs
        JOIN follows mine ON mine.follower_id = sqlc.arg('viewer_id') AND mine.following_id = theirs.follower_id
        JOIN users m ON m.id = theirs.follower_id
        WHERE theirs.following_id = u.id
        ORDER BY theirs.created_at DESC
        LIMIT 3)::text[] AS mutual_names
FROM person u;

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

-- name: SuggestedHosts :many
-- Hosts worth following for someone new: people with events still to come,
-- those hosting in the viewer's city first, then the most followed. Never
-- the viewer, anyone they already follow, or anyone either side of a block.
WITH me AS (SELECT u.id, u.city FROM users u WHERE u.id = sqlc.arg('viewer_id')::uuid)
SELECT h.id, h.full_name, h.handle, h.avatar_url, h.followers_count,
    count(*)::integer AS upcoming_events,
    bool_or(me.city <> '' AND lower(e.city) = lower(me.city))::boolean AS in_my_city
FROM events e
JOIN users h ON h.id = e.organizer_id AND h.deleted_at IS NULL
CROSS JOIN me
WHERE e.status = 'published' AND e.series_ends_at > now() AND h.id <> me.id
  AND NOT EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = me.id AND f.following_id = h.id)
  AND NOT EXISTS (SELECT 1 FROM blocks b
                  WHERE (b.blocker_id = h.id AND b.blocked_id = me.id) OR (b.blocker_id = me.id AND b.blocked_id = h.id))
GROUP BY h.id
ORDER BY in_my_city DESC, h.followers_count DESC, upcoming_events DESC, h.id
LIMIT sqlc.arg('row_limit');
