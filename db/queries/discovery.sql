-- Discovery reads dates, not events: a weekly night shows up on the Friday
-- you're looking at, with that Friday's id, so the page and the ticket that
-- follow are for that date. Lists show each event once, at its first date
-- inside the window asked for. Organizers who have blocked the viewer, or
-- whom the viewer blocked, are left out everywhere.

-- name: HomeViewer :one
-- What Home needs to know about the person: their city, their scenes, and
-- the scene chips to show (their picks, else the first few categories).
SELECT u.city, u.preferred_categories,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('slug', c.slug, 'name', c.name, 'iconKey', c.icon_key) ORDER BY c.sort_order)
        FROM (SELECT c.slug, c.name, c.icon_key, c.sort_order FROM categories c
              WHERE c.is_active AND (cardinality(u.preferred_categories) = 0 OR c.slug = ANY(u.preferred_categories))
              ORDER BY c.sort_order LIMIT 6) c), '[]')::jsonb AS scenes
FROM users u WHERE u.id = $1 AND u.deleted_at IS NULL;

-- name: HomeCandidates :many
-- Dates in the next two months (in the person's city when they have one),
-- with what ranking needs: categories, whether they follow the host, and
-- how many people saved the event this week. An event paid to be featured
-- today (a Lagos day) comes back however far off it is, at its next date.
WITH featured AS MATERIALIZED (
    SELECT fs.event_id, fs.booking_id, COALESCE(st.views, 0) AS views
    FROM featured_slots fs JOIN featured_bookings fb ON fb.id = fs.booking_id AND fb.status = 'paid'
    LEFT JOIN ad_stats st ON st.day = fs.day AND st.booking_id = fs.booking_id AND st.format = 'featured'
    WHERE fs.format = 'featured' AND fs.day = (now() AT TIME ZONE 'Africa/Lagos')::date
), dates AS (
    SELECT d.id, d.event_id, d.starts_at, d.ends_at FROM event_occurrences d
    WHERE d.status = 'scheduled' AND d.ends_at > now() AND d.starts_at < sqlc.arg('until')::timestamptz
    UNION ALL
    SELECT nx.id, f.event_id, nx.starts_at, nx.ends_at FROM featured f
    CROSS JOIN LATERAL (SELECT d.id, d.starts_at, d.ends_at FROM event_occurrences d
                        WHERE d.event_id = f.event_id AND d.status = 'scheduled' AND d.ends_at > now()
                        ORDER BY d.starts_at LIMIT 1) nx
    WHERE nx.starts_at >= sqlc.arg('until')::timestamptz
)
SELECT o.id AS date_id, o.starts_at, o.ends_at,
    e.id, e.status, e.name, e.image_url, e.recurrence, e.timezone, e.address, e.city,
    e.is_paid, e.price_from_kobo, e.currency, v.name AS venue_name,
    ARRAY(SELECT c.slug FROM event_categories ec JOIN categories c ON c.id = ec.category_id WHERE ec.event_id = e.id)::text[] AS categories,
    EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = sqlc.arg('viewer_id')::uuid AND f.following_id = e.organizer_id) AS host_followed,
    EXISTS (SELECT 1 FROM saved_events s WHERE s.user_id = sqlc.arg('viewer_id')::uuid AND s.event_id = e.id) AS saved,
    (SELECT count(*) FROM saved_events s WHERE s.event_id = e.id AND s.created_at > now() - interval '7 days')::integer AS saves_this_week,
    (ft.event_id IS NOT NULL)::boolean AS featured,
    COALESCE(ft.booking_id::text, '')::text AS ad_id, COALESCE(ft.views, 0)::integer AS ad_views,
    -- People the viewer follows who hold a ticket for this date and share
    -- where they go with followers.
    ARRAY(SELECT DISTINCT fu.full_name FROM tickets k
          JOIN follows f ON f.following_id = k.holder_id AND f.follower_id = sqlc.arg('viewer_id')::uuid
          JOIN users fu ON fu.id = k.holder_id AND fu.share_activity AND fu.deleted_at IS NULL
          WHERE k.date_id = o.id AND k.status IN ('valid', 'used'))::text[] AS friends_going,
    -- The same people as cards (up to 5), for faces.
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', p.id, 'fullName', p.full_name, 'handle', p.handle, 'avatarUrl', p.avatar_url)
                               ORDER BY p.full_name)
              FROM (SELECT DISTINCT fu.id, fu.full_name, fu.handle, fu.avatar_url FROM tickets k
                    JOIN follows f ON f.following_id = k.holder_id AND f.follower_id = sqlc.arg('viewer_id')::uuid
                    JOIN users fu ON fu.id = k.holder_id AND fu.share_activity AND fu.deleted_at IS NULL
                    WHERE k.date_id = o.id AND k.status IN ('valid', 'used')
                    ORDER BY fu.full_name LIMIT 5) p), '[]')::jsonb AS friend_people
FROM dates o
JOIN events e ON e.id = o.event_id
LEFT JOIN featured ft ON ft.event_id = e.id
LEFT JOIN venues v ON v.id = e.venue_id
WHERE e.status = 'published'
  AND (sqlc.narg('city')::text IS NULL OR lower(e.city) = lower(sqlc.narg('city')::text))
  AND NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.arg('viewer_id')::uuid)
         OR (b.blocker_id = sqlc.arg('viewer_id')::uuid AND b.blocked_id = e.organizer_id))
-- Featured dates first, then dates friends are going to, so a busy few
-- weeks can't push a paid place or a friend out of the 300 that ranking
-- looks at.
ORDER BY featured DESC,
    (o.id IN (SELECT k.date_id FROM follows f
              JOIN tickets k ON k.holder_id = f.following_id AND k.status IN ('valid', 'used')
              JOIN users fu ON fu.id = k.holder_id AND fu.share_activity AND fu.deleted_at IS NULL
              WHERE f.follower_id = sqlc.arg('viewer_id')::uuid)) DESC,
    o.starts_at
LIMIT 300;

-- name: FeaturedToday :many
-- Events paid to be featured today, each at its next date, for people
-- without a Home of their own: the web, signed out. A city narrows it. The
-- least seen today come first.
SELECT nx.id AS date_id, nx.starts_at, nx.ends_at,
    e.id, e.status, e.name, e.image_url, e.recurrence, e.timezone, e.address, e.city,
    e.is_paid, e.price_from_kobo, e.currency, v.name AS venue_name,
    EXISTS (SELECT 1 FROM saved_events s WHERE s.user_id = sqlc.narg('viewer_id')::uuid AND s.event_id = e.id) AS saved, fs.booking_id AS ad_id
FROM featured_slots fs
JOIN featured_bookings fb ON fb.id = fs.booking_id AND fb.status = 'paid'
JOIN events e ON e.id = fs.event_id AND e.status = 'published'
CROSS JOIN LATERAL (SELECT d.id, d.starts_at, d.ends_at FROM event_occurrences d
                    WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()
                    ORDER BY d.starts_at LIMIT 1) nx
LEFT JOIN venues v ON v.id = e.venue_id
LEFT JOIN ad_stats st ON st.day = fs.day AND st.booking_id = fs.booking_id AND st.format = 'featured'
WHERE fs.format = 'featured' AND fs.day = (now() AT TIME ZONE 'Africa/Lagos')::date
  AND (sqlc.narg('city')::text IS NULL OR lower(e.city) = lower(sqlc.narg('city')::text))
  AND (sqlc.narg('viewer_id')::uuid IS NULL OR NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.narg('viewer_id')::uuid)
         OR (b.blocker_id = sqlc.narg('viewer_id')::uuid AND b.blocked_id = e.organizer_id)))
ORDER BY COALESCE(st.views, 0), random();

-- name: Discover :many
-- The Discover list. Each event once, at its first date in the window,
-- soonest first or cheapest first, a page at a time from a keyset cursor.
WITH matching AS (
    SELECT DISTINCT ON (o.event_id) o.id AS date_id, o.event_id, o.starts_at, o.ends_at
    FROM event_occurrences o
    JOIN events e ON e.id = o.event_id
    WHERE o.status = 'scheduled' AND e.status = 'published'
      AND o.ends_at > sqlc.arg('window_from')::timestamptz AND o.starts_at < sqlc.arg('window_to')::timestamptz
      AND (NOT sqlc.arg('live_only')::boolean OR (o.starts_at <= now() AND o.ends_at > now()))
      AND (NOT sqlc.arg('free_only')::boolean OR NOT e.is_paid)
      AND (sqlc.narg('price_max')::bigint IS NULL OR e.price_from_kobo <= sqlc.narg('price_max')::bigint)
      AND (sqlc.narg('city')::text IS NULL OR lower(e.city) = lower(sqlc.narg('city')::text))
      AND (sqlc.narg('category')::text IS NULL OR EXISTS (
          SELECT 1 FROM event_categories ec JOIN categories c ON c.id = ec.category_id
          WHERE ec.event_id = e.id AND c.slug = sqlc.narg('category')::text))
      AND (sqlc.narg('near_lat')::float8 IS NULL OR ST_DWithin(e.location,
          ST_SetSRID(ST_MakePoint(sqlc.narg('near_lng')::float8, sqlc.narg('near_lat')::float8), 4326)::geography,
          sqlc.arg('radius_m')::float8))
      AND (sqlc.narg('viewer_id')::uuid IS NULL OR NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.narg('viewer_id')::uuid)
             OR (b.blocker_id = sqlc.narg('viewer_id')::uuid AND b.blocked_id = e.organizer_id)))
    ORDER BY o.event_id, o.starts_at
)
SELECT m.date_id, m.starts_at, m.ends_at,
    e.id, e.status, e.name, e.image_url, e.recurrence, e.timezone, e.address, e.city,
    e.is_paid, e.price_from_kobo, e.currency, v.name AS venue_name,
    EXISTS (SELECT 1 FROM saved_events s WHERE s.user_id = sqlc.narg('viewer_id')::uuid AND s.event_id = e.id) AS saved
FROM matching m
JOIN events e ON e.id = m.event_id
LEFT JOIN venues v ON v.id = e.venue_id
WHERE sqlc.narg('after_at')::timestamptz IS NULL
   OR (NOT sqlc.arg('cheapest')::boolean
       AND (m.starts_at, m.date_id) > (sqlc.narg('after_at')::timestamptz, sqlc.narg('after_id')::uuid))
   OR (sqlc.arg('cheapest')::boolean
       AND (e.price_from_kobo, m.starts_at, m.date_id)
           > (sqlc.arg('after_price')::bigint, sqlc.narg('after_at')::timestamptz, sqlc.narg('after_id')::uuid))
ORDER BY CASE WHEN sqlc.arg('cheapest')::boolean THEN e.price_from_kobo END ASC, m.starts_at, m.date_id
LIMIT sqlc.arg('row_limit');

-- name: MapPins :many
-- Events around a point, each at its first date in the window, with
-- whether that date is happening now or sold out. Each nearby event's first
-- date is found through the dates index, one look-up per event: the
-- planner can badly misjudge how many events are near a point, and a plan
-- built on that guess (scanning every date once per event) is slow.
WITH near AS (
    SELECT e.id FROM events e
    WHERE e.status = 'published' AND e.series_ends_at > sqlc.arg('window_from')::timestamptz
      AND (NOT sqlc.arg('free_only')::boolean OR NOT e.is_paid)
      AND (sqlc.narg('price_max')::bigint IS NULL OR e.price_from_kobo <= sqlc.narg('price_max')::bigint)
      AND (sqlc.narg('category')::text IS NULL OR EXISTS (
          SELECT 1 FROM event_categories ec JOIN categories c ON c.id = ec.category_id
          WHERE ec.event_id = e.id AND c.slug = sqlc.narg('category')::text))
      AND ST_DWithin(e.location,
          ST_SetSRID(ST_MakePoint(sqlc.arg('lng')::float8, sqlc.arg('lat')::float8), 4326)::geography,
          sqlc.arg('radius_m')::float8)
      AND (sqlc.narg('viewer_id')::uuid IS NULL OR NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.narg('viewer_id')::uuid)
             OR (b.blocker_id = sqlc.narg('viewer_id')::uuid AND b.blocked_id = e.organizer_id)))
), matching AS (
    SELECT f.date_id, n.id AS event_id, f.starts_at, f.ends_at
    FROM near n
    JOIN LATERAL (
        SELECT o.id AS date_id, o.starts_at, o.ends_at FROM event_occurrences o
        WHERE o.event_id = n.id AND o.status = 'scheduled'
          AND o.ends_at > sqlc.arg('window_from')::timestamptz AND o.starts_at < sqlc.arg('window_to')::timestamptz
          AND (NOT sqlc.arg('live_only')::boolean OR (o.starts_at <= now() AND o.ends_at > now()))
        ORDER BY o.starts_at
        LIMIT 1) f ON true
)
SELECT m.date_id, m.starts_at, m.ends_at, e.id, e.name, e.image_url, e.latitude, e.longitude,
    e.is_paid, e.price_from_kobo, e.currency, v.name AS venue_name,
    (m.starts_at <= now() AND m.ends_at > now()) AS live_now,
    (e.capacity > 0 AND COALESCE((SELECT sum(ts.sold + ts.held) FROM tier_sales ts WHERE ts.occurrence_id = m.date_id), 0) >= e.capacity) AS sold_out
FROM matching m
JOIN events e ON e.id = m.event_id
LEFT JOIN venues v ON v.id = e.venue_id
ORDER BY m.starts_at, m.date_id
LIMIT sqlc.arg('row_limit');

-- name: CalendarMonth :many
-- How many events start on each day of a month, in the viewer's zone.
SELECT to_char(o.starts_at AT TIME ZONE sqlc.arg('zone')::text, 'YYYY-MM-DD')::text AS day,
    count(DISTINCT o.event_id)::integer AS events
FROM event_occurrences o
JOIN events e ON e.id = o.event_id
WHERE o.status = 'scheduled' AND e.status = 'published'
  AND o.starts_at >= sqlc.arg('month_from')::timestamptz AND o.starts_at < sqlc.arg('month_to')::timestamptz
  AND (NOT sqlc.arg('free_only')::boolean OR NOT e.is_paid)
  AND (sqlc.narg('city')::text IS NULL OR lower(e.city) = lower(sqlc.narg('city')::text))
  AND (sqlc.narg('category')::text IS NULL OR EXISTS (
      SELECT 1 FROM event_categories ec JOIN categories c ON c.id = ec.category_id
      WHERE ec.event_id = e.id AND c.slug = sqlc.narg('category')::text))
  AND (sqlc.narg('viewer_id')::uuid IS NULL OR NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.narg('viewer_id')::uuid)
         OR (b.blocker_id = sqlc.narg('viewer_id')::uuid AND b.blocked_id = e.organizer_id)))
GROUP BY 1
ORDER BY 1;

-- name: SearchEvents :many
-- Events still to come whose name matches, at their next date.
SELECT nx.id AS date_id, nx.starts_at, nx.ends_at,
    e.id, e.status, e.name, e.image_url, e.recurrence, e.timezone, e.address, e.city,
    e.is_paid, e.price_from_kobo, e.currency, v.name AS venue_name,
    EXISTS (SELECT 1 FROM saved_events s WHERE s.user_id = sqlc.narg('viewer_id')::uuid AND s.event_id = e.id) AS saved
FROM events e
JOIN LATERAL (
    SELECT d.id, d.starts_at, d.ends_at FROM event_occurrences d
    WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()
    ORDER BY d.starts_at LIMIT 1) nx ON true
LEFT JOIN venues v ON v.id = e.venue_id
WHERE e.status = 'published' AND e.series_ends_at > now()
  AND e.name ILIKE sqlc.arg('pattern')::text
  AND (sqlc.narg('viewer_id')::uuid IS NULL OR NOT EXISTS (
      SELECT 1 FROM blocks b
      WHERE (b.blocker_id = e.organizer_id AND b.blocked_id = sqlc.narg('viewer_id')::uuid)
         OR (b.blocker_id = sqlc.narg('viewer_id')::uuid AND b.blocked_id = e.organizer_id)))
-- What's asked for by name, then the next 7 days, up to 30, and later.
ORDER BY (e.name ILIKE sqlc.arg('prefix')::text) DESC,
    CASE WHEN nx.starts_at < now() + interval '7 days' THEN 0 WHEN nx.starts_at < now() + interval '30 days' THEN 1 ELSE 2 END,
    similarity(e.name, sqlc.arg('term')::text) DESC, nx.starts_at
LIMIT sqlc.arg('row_limit');

-- name: SearchVenues :many
-- Places whose name matches, busiest first.
SELECT v.id, v.name, v.verified,
    (SELECT count(*) FROM events e WHERE e.venue_id = v.id AND e.status = 'published' AND e.series_ends_at > now())::integer AS upcoming_events
FROM venues v
WHERE v.normalized_name ILIKE sqlc.arg('pattern')::text
ORDER BY upcoming_events DESC, similarity(v.normalized_name, sqlc.arg('term')::text) DESC, v.name
LIMIT sqlc.arg('row_limit');

-- name: NextNight :one
-- The viewer's next date with a ticket whose door hasn't closed.
SELECT d.id AS date_id, d.starts_at, d.ends_at, e.id, e.status, e.name, e.image_url, e.recurrence, e.timezone, e.address, e.city,
    e.is_paid, e.price_from_kobo, e.currency, v.name AS venue_name, count(k.id)::integer AS tickets
FROM tickets k
JOIN event_occurrences d ON d.id = k.date_id AND d.status = 'scheduled' AND d.ends_at > now()
JOIN events e ON e.id = k.event_id
LEFT JOIN venues v ON v.id = e.venue_id
WHERE k.holder_id = $1 AND k.status = 'valid'
GROUP BY d.id, e.id, v.name
ORDER BY d.starts_at
LIMIT 1;

-- name: DiscoverCities :many
-- Cities with published events still to come, busiest first, for the
-- location filter. Spelled as most of their events spell them.
SELECT (array_agg(e.city ORDER BY e.created_at))[1]::text AS city, count(*)::integer AS events
FROM events e
WHERE e.status = 'published' AND e.series_ends_at > now() AND btrim(e.city) <> ''
GROUP BY lower(btrim(e.city))
ORDER BY count(*) DESC, lower(btrim(e.city))
LIMIT 50;
