-- Vera's assistant: what she may see, the daily limit, the conversation,
-- and the reads behind her tools. Her tools only read, and only what the
-- person could see on Discover and on event pages: blocked hosts are left
-- out everywhere, as there.

-- name: AssistantSettings :one
-- The person's switches (defaults when they've never changed them) and how
-- many messages they've sent today.
SELECT COALESCE(s.enabled, true)::boolean AS enabled,
    COALESCE(s.sees_location, true)::boolean AS sees_location,
    COALESCE(s.sees_weather, true)::boolean AS sees_weather,
    COALESCE(s.sees_following, true)::boolean AS sees_following,
    COALESCE(s.sees_calendar, false)::boolean AS sees_calendar,
    COALESCE(s.sees_budget, false)::boolean AS sees_budget,
    s.weekly_budget_kobo,
    (CASE WHEN s.usage_day = sqlc.arg('day')::date THEN s.usage_count ELSE 0 END)::integer AS used_today,
    COALESCE(s.unlimited, false)::boolean AS unlimited
FROM users u
LEFT JOIN assistant_settings s ON s.user_id = u.id
WHERE u.id = sqlc.arg('user_id') AND u.deleted_at IS NULL;

-- name: UpdateAssistantSettings :one
-- Changes only what's sent. The budget can be cleared, so whether to touch
-- it is its own flag.
INSERT INTO assistant_settings AS s (user_id, enabled, sees_location, sees_weather, sees_following, sees_calendar, sees_budget, weekly_budget_kobo)
SELECT u.id,
    COALESCE(sqlc.narg('enabled')::boolean, true),
    COALESCE(sqlc.narg('sees_location')::boolean, true),
    COALESCE(sqlc.narg('sees_weather')::boolean, true),
    COALESCE(sqlc.narg('sees_following')::boolean, true),
    COALESCE(sqlc.narg('sees_calendar')::boolean, false),
    COALESCE(sqlc.narg('sees_budget')::boolean, false),
    CASE WHEN sqlc.arg('set_budget')::boolean THEN sqlc.narg('weekly_budget_kobo')::bigint END
FROM users u WHERE u.id = sqlc.arg('user_id') AND u.deleted_at IS NULL
ON CONFLICT (user_id) DO UPDATE SET
    enabled        = COALESCE(sqlc.narg('enabled')::boolean, s.enabled),
    sees_location  = COALESCE(sqlc.narg('sees_location')::boolean, s.sees_location),
    sees_weather   = COALESCE(sqlc.narg('sees_weather')::boolean, s.sees_weather),
    sees_following = COALESCE(sqlc.narg('sees_following')::boolean, s.sees_following),
    sees_calendar  = COALESCE(sqlc.narg('sees_calendar')::boolean, s.sees_calendar),
    sees_budget    = COALESCE(sqlc.narg('sees_budget')::boolean, s.sees_budget),
    weekly_budget_kobo = CASE WHEN sqlc.arg('set_budget')::boolean THEN sqlc.narg('weekly_budget_kobo')::bigint ELSE s.weekly_budget_kobo END,
    updated_at     = now()
RETURNING s.enabled, s.sees_location, s.sees_weather, s.sees_following, s.sees_calendar, s.sees_budget, s.weekly_budget_kobo,
    (CASE WHEN s.usage_day = sqlc.arg('day')::date THEN s.usage_count ELSE 0 END)::integer AS used_today, s.unlimited;

-- name: ClaimAssistantMessage :one
-- Takes one message from today's allowance, in one statement so two quick
-- sends can't both slip past the limit, and returns everything the reply
-- needs to know about the person: their switches, their city, and what
-- they've spent on tickets this week (only when they've shared a budget).
-- No row: they've turned the assistant off, or used today's messages
-- (which someone unlimited never does).
INSERT INTO assistant_settings AS s (user_id, usage_day, usage_count)
SELECT u.id, sqlc.arg('day')::date, 1 FROM users u WHERE u.id = sqlc.arg('user_id') AND u.deleted_at IS NULL
ON CONFLICT (user_id) DO UPDATE SET
    usage_count = CASE WHEN s.usage_day = EXCLUDED.usage_day THEN s.usage_count + 1 ELSE 1 END,
    usage_day   = EXCLUDED.usage_day
WHERE s.enabled AND (s.unlimited OR s.usage_day IS DISTINCT FROM EXCLUDED.usage_day OR s.usage_count < sqlc.arg('daily_limit')::integer)
RETURNING s.sees_location, s.sees_weather, s.sees_following, s.sees_calendar, s.sees_budget, s.weekly_budget_kobo, s.usage_count, s.unlimited,
    COALESCE((SELECT u.city FROM users u WHERE u.id = s.user_id), '')::text AS city,
    COALESCE(CASE WHEN s.sees_budget AND s.weekly_budget_kobo IS NOT NULL THEN
        (SELECT sum(o.total_kobo) FROM orders o
         WHERE o.buyer_id = s.user_id AND o.status = 'paid' AND o.paid_at >= sqlc.arg('week_start')::timestamptz)
     END, 0)::bigint AS spent_kobo;

-- name: ReleaseAssistantMessage :exec
-- A reply she couldn't give doesn't cost a message.
UPDATE assistant_settings SET usage_count = greatest(usage_count - 1, 0)
WHERE user_id = sqlc.arg('user_id') AND usage_day = sqlc.arg('day')::date;

-- name: AssistantMessagesPage :many
-- Newest first, a page at a time.
SELECT id, role, content, picks, inputs, created_at FROM assistant_messages
WHERE user_id = sqlc.arg('user_id')
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('row_limit');

-- name: SaveAssistantExchange :many
-- The question and the reply, together.
INSERT INTO assistant_messages (user_id, role, content, picks, inputs, created_at)
VALUES (sqlc.arg('user_id'), 'user', sqlc.arg('question'), '[]', '{}', sqlc.arg('asked_at')::timestamptz),
       (sqlc.arg('user_id'), 'assistant', sqlc.arg('reply'), sqlc.arg('picks')::jsonb, sqlc.arg('inputs')::text[],
        sqlc.arg('asked_at')::timestamptz + interval '1 millisecond')
RETURNING id, role, content, picks, inputs, created_at;

-- name: ClearAssistantMessages :exec
DELETE FROM assistant_messages WHERE user_id = $1;

-- name: AssistantSearch :many
-- Events for the assistant: each once, at its first date in the window,
-- near the person (or in their city). Ones matching the words come first,
-- then ones friends are going to, then ones from hosts they follow, then
-- the soonest. Friends and hosts only count when the person lets her use
-- who they follow.
WITH matching AS (
    SELECT DISTINCT ON (o.event_id) o.id AS date_id, o.event_id, o.starts_at, o.ends_at
    FROM event_occurrences o
    JOIN events e ON e.id = o.event_id
    WHERE o.status = 'scheduled' AND e.status = 'published'
      AND o.ends_at > sqlc.arg('window_from')::timestamptz AND o.starts_at < sqlc.arg('window_to')::timestamptz
      AND (NOT sqlc.arg('live_only')::boolean OR (o.starts_at <= now() AND o.ends_at > now()))
      AND (sqlc.arg('include_live')::boolean OR o.starts_at > GREATEST(now(), sqlc.arg('window_from')::timestamptz))
      AND (NOT sqlc.arg('free_only')::boolean OR NOT e.is_paid)
      AND (sqlc.narg('price_max')::bigint IS NULL OR e.price_from_kobo <= sqlc.narg('price_max')::bigint)
      AND (sqlc.narg('near_lat')::float8 IS NULL OR ST_DWithin(e.location,
          ST_SetSRID(ST_MakePoint(sqlc.narg('near_lng')::float8, sqlc.narg('near_lat')::float8), 4326)::geography,
          sqlc.arg('radius_m')::float8))
      AND (sqlc.narg('near_lat')::float8 IS NOT NULL OR sqlc.narg('city')::text IS NULL
           OR e.place = place_key(sqlc.narg('city')::text))
      AND NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
             OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = e.organizer_id))
    ORDER BY o.event_id, o.starts_at
), described AS (
    SELECT m.date_id, m.starts_at, m.ends_at,
        e.id, e.name, e.image_url, e.address, e.city, e.is_paid, e.price_from_kobo, e.currency,
        v.name AS venue_name,
        (sqlc.narg('pattern')::text IS NOT NULL AND (
            e.name ILIKE sqlc.narg('pattern')::text OR e.description ILIKE sqlc.narg('pattern')::text
            OR COALESCE(v.name ILIKE sqlc.narg('pattern')::text, false)
            OR EXISTS (SELECT 1 FROM event_categories ec JOIN categories c ON c.id = ec.category_id
                       WHERE ec.event_id = e.id AND c.name ILIKE sqlc.narg('pattern')::text))) AS matched,
        (CASE WHEN sqlc.arg('use_following')::boolean THEN
            ARRAY(SELECT DISTINCT fu.full_name FROM tickets k
                  JOIN follows f ON f.following_id = k.holder_id AND f.follower_id = sqlc.arg('viewer_id')::uuid
                  JOIN users fu ON fu.id = k.holder_id AND fu.share_activity AND fu.deleted_at IS NULL
                  WHERE k.date_id = m.date_id AND k.status IN ('valid', 'used'))
         ELSE '{}' END)::text[] AS friends_going,
        (sqlc.arg('use_following')::boolean AND EXISTS (
            SELECT 1 FROM follows f WHERE f.follower_id = sqlc.arg('viewer_id')::uuid AND f.following_id = e.organizer_id)) AS host_followed,
        -- -1 when the person isn't sharing where they are.
        COALESCE(CASE WHEN sqlc.narg('near_lat')::float8 IS NOT NULL THEN
            ST_Distance(e.location, ST_SetSRID(ST_MakePoint(sqlc.narg('near_lng')::float8, sqlc.narg('near_lat')::float8), 4326)::geography) / 1000
         END, -1)::float8 AS distance_km,
        (EXISTS (SELECT 1 FROM ticket_tiers t WHERE t.event_id = e.id)
         AND COALESCE((SELECT sum(t.quantity) FROM ticket_tiers t WHERE t.event_id = e.id), 0)
             <= COALESCE((SELECT sum(ts.sold + ts.held) FROM tier_sales ts WHERE ts.occurrence_id = m.date_id), 0)) AS sold_out
    FROM matching m
    JOIN events e ON e.id = m.event_id
    LEFT JOIN venues v ON v.id = e.venue_id
)
SELECT d.date_id, d.starts_at, d.ends_at, d.id, d.name, d.image_url, d.address, d.city, d.is_paid,
    d.price_from_kobo, d.currency, d.venue_name, d.matched::boolean AS matched, d.friends_going,
    d.host_followed::boolean AS host_followed, d.distance_km, d.sold_out::boolean AS sold_out
FROM described d
WHERE NOT sqlc.arg('friends_only')::boolean OR cardinality(d.friends_going) > 0
ORDER BY d.matched DESC, cardinality(d.friends_going) DESC, d.host_followed DESC, d.starts_at
LIMIT 8;

-- name: AssistantEventDetails :one
-- Everything she needs to answer about one event, by id or by name: the
-- date on now, else the next one, else the last; each ticket type with
-- what's left for that date and when it's on sale; the host; and how many
-- tickets the person holds for it.
WITH target AS (
    SELECT e.id FROM events e
    WHERE e.status <> 'draft'
      AND ((sqlc.narg('event_id')::uuid IS NOT NULL AND e.id = sqlc.narg('event_id')::uuid)
        OR (sqlc.narg('event_id')::uuid IS NULL AND e.name ILIKE sqlc.arg('pattern')::text))
      AND NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
             OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = e.organizer_id))
    ORDER BY (e.series_ends_at > now()) DESC, similarity(e.name, sqlc.arg('term')::text) DESC, e.series_ends_at DESC
    LIMIT 1
), chosen AS (
    SELECT d.id, d.starts_at, d.ends_at, d.status FROM event_occurrences d JOIN target t ON d.event_id = t.id
    ORDER BY (d.status = 'scheduled' AND d.ends_at > now()) DESC,
        CASE WHEN d.ends_at > now() THEN d.starts_at END ASC, d.starts_at DESC
    LIMIT 1
)
SELECT e.id, e.name, e.status, left(e.description, 700)::text AS description, e.image_url, e.address, e.city,
    e.recurrence, e.is_paid, e.price_from_kobo, e.resale_enabled, e.cancellation_reason,
    e.rating_count, e.rating_total, v.name AS venue_name, h.full_name AS host_name,
    c.id AS date_id, c.starts_at, c.ends_at, c.status AS date_status,
    COALESCE((SELECT jsonb_agg(jsonb_build_object(
                'name', t.name, 'priceKobo', t.price_kobo,
                'left', greatest(t.quantity - COALESCE(ts.sold + ts.held, 0), 0),
                'availableFrom', t.available_from, 'availableUntil', t.available_until) ORDER BY t.sort_order)
              FROM ticket_tiers t LEFT JOIN tier_sales ts ON ts.tier_id = t.id AND ts.occurrence_id = c.id
              WHERE t.event_id = e.id), '[]')::jsonb AS tiers,
    (SELECT count(*) FROM tickets k WHERE k.event_id = e.id AND k.holder_id = sqlc.arg('viewer_id')::uuid AND k.status = 'valid')::integer AS my_tickets
FROM target x
JOIN events e ON e.id = x.id
JOIN users h ON h.id = e.organizer_id
LEFT JOIN venues v ON v.id = e.venue_id
LEFT JOIN chosen c ON true;

-- name: AssistantMyTickets :many
-- The person's tickets for dates still to come, a line per date.
SELECT e.id AS event_id, e.name, d.id AS date_id, d.starts_at, d.ends_at, e.image_url, e.address,
    e.is_paid, e.price_from_kobo, count(*)::integer AS tickets
FROM tickets k
JOIN event_occurrences d ON d.id = k.date_id
JOIN events e ON e.id = k.event_id
WHERE k.holder_id = sqlc.arg('viewer_id') AND k.status = 'valid' AND d.status = 'scheduled' AND d.ends_at > now()
GROUP BY e.id, d.id
ORDER BY d.starts_at
LIMIT 20;

-- name: AssistantHiddenEvents :many
-- Of the events shown in earlier replies, the ones whose host the person
-- has blocked (or who blocked them) since: their old cards don't come back.
SELECT e.id FROM events e
WHERE e.id = ANY(sqlc.arg('event_ids')::uuid[])
  AND EXISTS (SELECT 1 FROM blocks b
              WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
                 OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = e.organizer_id));
