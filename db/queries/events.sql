-- name: ListCategories :many
SELECT slug, name, icon_key, description FROM categories WHERE is_active ORDER BY sort_order, name;

-- name: FindOrCreateVenue :one
-- The same place typed the same way, within 200 m, is one venue.
WITH found AS (
    SELECT v.id FROM venues v
    WHERE v.normalized_name = sqlc.arg('normalized_name')
      AND ST_DWithin(v.location, ST_SetSRID(ST_MakePoint(sqlc.arg('longitude')::float8, sqlc.arg('latitude')::float8), 4326)::geography, 200)
    ORDER BY v.verified DESC, v.created_at
    LIMIT 1
), created AS (
    INSERT INTO venues (name, normalized_name, latitude, longitude)
    SELECT sqlc.arg('name'), sqlc.arg('normalized_name'), sqlc.arg('latitude')::float8, sqlc.arg('longitude')::float8
    WHERE NOT EXISTS (SELECT 1 FROM found)
    RETURNING id
)
SELECT id FROM found UNION ALL SELECT id FROM created;

-- name: CreateEvent :one
INSERT INTO events (
    organizer_id, venue_id, status, name, description, image_url, address, city, country,
    latitude, longitude, geofence_radius_m, starts_at, ends_at, timezone,
    recurrence, recurrence_interval, recurrence_days, recurrence_day_of_month, recurrence_week_of_month,
    recurrence_weekday, recurrence_until, occurrences_through, series_ends_at,
    is_paid, price_from_kobo, capacity, platform_fee_bps, fee_mode, published_at
) VALUES (
    sqlc.arg('organizer_id'), sqlc.narg('venue_id'), sqlc.arg('status'), sqlc.arg('name'), sqlc.arg('description'),
    sqlc.arg('image_url'), sqlc.arg('address'), sqlc.arg('city'), sqlc.arg('country'),
    sqlc.arg('latitude'), sqlc.arg('longitude'), sqlc.arg('geofence_radius_m'), sqlc.arg('starts_at'), sqlc.arg('ends_at'),
    sqlc.arg('timezone'), sqlc.arg('recurrence'), sqlc.arg('recurrence_interval'), sqlc.arg('recurrence_days'),
    sqlc.narg('recurrence_day_of_month'), sqlc.narg('recurrence_week_of_month'), sqlc.narg('recurrence_weekday'),
    sqlc.narg('recurrence_until'), sqlc.narg('occurrences_through'), sqlc.arg('series_ends_at'),
    sqlc.arg('is_paid'), sqlc.arg('price_from_kobo'), sqlc.arg('capacity'),
    sqlc.arg('platform_fee_bps'), sqlc.arg('fee_mode'),
    CASE WHEN sqlc.arg('status')::text = 'published' THEN now() END
)
RETURNING id;

-- name: UpdateEvent :one
-- Fields left out keep their value. Tier totals are sent only when the tiers
-- change. Categories, when set_categories is true, become exactly the active
-- ones named; matched says how many names were real, so the caller can
-- refuse unknown ones.
WITH changed AS (
    UPDATE events ev SET
        venue_id          = CASE WHEN sqlc.arg('set_venue')::boolean THEN sqlc.narg('venue_id')::uuid ELSE ev.venue_id END,
        name              = COALESCE(sqlc.narg('name'), ev.name),
        description       = COALESCE(sqlc.narg('description'), ev.description),
        image_url         = COALESCE(sqlc.narg('image_url'), ev.image_url),
        address           = COALESCE(sqlc.narg('address'), ev.address),
        city              = COALESCE(sqlc.narg('city'), ev.city),
        country           = COALESCE(sqlc.narg('country'), ev.country),
        latitude          = COALESCE(sqlc.narg('latitude'), ev.latitude),
        longitude         = COALESCE(sqlc.narg('longitude'), ev.longitude),
        geofence_radius_m = COALESCE(sqlc.narg('geofence_radius_m'), ev.geofence_radius_m),
        starts_at         = CASE WHEN sqlc.arg('set_schedule')::boolean THEN sqlc.arg('starts_at')::timestamptz ELSE ev.starts_at END,
        ends_at           = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.arg('ends_at')::timestamptz ELSE ev.ends_at END,
        timezone          = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.arg('timezone')::text ELSE ev.timezone END,
        recurrence        = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.arg('recurrence')::text ELSE ev.recurrence END,
        recurrence_interval = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.arg('recurrence_interval')::smallint ELSE ev.recurrence_interval END,
        recurrence_days   = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.arg('recurrence_days')::smallint[] ELSE ev.recurrence_days END,
        recurrence_day_of_month = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.narg('recurrence_day_of_month')::smallint ELSE ev.recurrence_day_of_month END,
        recurrence_week_of_month = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.narg('recurrence_week_of_month')::smallint ELSE ev.recurrence_week_of_month END,
        recurrence_weekday = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.narg('recurrence_weekday')::smallint ELSE ev.recurrence_weekday END,
        recurrence_until  = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.narg('recurrence_until')::date ELSE ev.recurrence_until END,
        occurrences_through = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.narg('occurrences_through')::timestamptz ELSE ev.occurrences_through END,
        series_ends_at    = CASE WHEN sqlc.arg('set_schedule') THEN sqlc.arg('series_ends_at')::timestamptz ELSE ev.series_ends_at END,
        fee_mode          = COALESCE(sqlc.narg('fee_mode'), ev.fee_mode),
        is_paid           = COALESCE(sqlc.narg('is_paid'), ev.is_paid),
        price_from_kobo   = COALESCE(sqlc.narg('price_from_kobo'), ev.price_from_kobo),
        capacity          = COALESCE(sqlc.narg('capacity'), ev.capacity),
        updated_at        = now()
    WHERE ev.id = sqlc.arg('id') AND ev.status <> 'cancelled'
    RETURNING ev.id
), matched AS (
    SELECT c.id FROM categories c
    WHERE sqlc.arg('set_categories')::boolean AND c.slug = ANY(sqlc.arg('slugs')::text[]) AND c.is_active
), removed AS (
    DELETE FROM event_categories ec USING changed
    WHERE sqlc.arg('set_categories')::boolean AND ec.event_id = changed.id
      AND ec.category_id NOT IN (SELECT m.id FROM matched m)
), added AS (
    INSERT INTO event_categories (event_id, category_id)
    SELECT changed.id, m.id FROM changed, matched m
    ON CONFLICT DO NOTHING
)
SELECT EXISTS (SELECT 1 FROM changed) AS updated, (SELECT count(*) FROM matched)::integer AS matched;

-- name: SyncParts :exec
-- Brings an event's tiers and dates in line with an edit, in one statement.
--
-- Tiers (when set_tiers): rows with an id are updated, rows without one are
-- added, and tiers missing from the list are removed. The caller has already
-- checked that no tier with sales is removed or cut below its sales.
--
-- Dates (when set_dates): moved dates keep their id, so tickets bought for a
-- date follow it when its time changes; dropped dates are deleted (never one
-- with sales); new dates are added.
WITH tier_input AS (
    SELECT (j->>'id')::uuid AS id, j->>'name' AS name, j->>'description' AS description,
        (j->>'price_kobo')::bigint AS price_kobo, (j->>'quantity')::integer AS quantity,
        (j->>'available_from')::timestamptz AS available_from, (j->>'available_until')::timestamptz AS available_until,
        (j->>'sort_order')::integer AS sort_order
    FROM jsonb_array_elements(sqlc.arg('tiers')::jsonb) AS j
    WHERE sqlc.arg('set_tiers')::boolean
), tiers_removed AS (
    DELETE FROM ticket_tiers tt
    WHERE sqlc.arg('set_tiers')::boolean AND tt.event_id = sqlc.arg('event_id')::uuid
      AND tt.id NOT IN (SELECT i.id FROM tier_input i WHERE i.id IS NOT NULL)
), tiers_updated AS (
    UPDATE ticket_tiers tt SET
        name = i.name, description = i.description, price_kobo = i.price_kobo, quantity = i.quantity,
        available_from = i.available_from, available_until = i.available_until, sort_order = i.sort_order
    FROM tier_input i
    WHERE tt.id = i.id AND tt.event_id = sqlc.arg('event_id')::uuid
), tiers_added AS (
    INSERT INTO ticket_tiers (event_id, name, description, price_kobo, quantity, available_from, available_until, sort_order)
    SELECT sqlc.arg('event_id')::uuid, i.name, i.description, i.price_kobo, i.quantity, i.available_from, i.available_until, i.sort_order
    FROM tier_input i WHERE i.id IS NULL
), dates_moved AS (
    UPDATE event_occurrences o SET starts_at = (j->>'starts_at')::timestamptz, ends_at = (j->>'ends_at')::timestamptz
    FROM jsonb_array_elements(sqlc.arg('moved_dates')::jsonb) AS j
    WHERE sqlc.arg('set_dates')::boolean AND o.id = (j->>'id')::uuid AND o.event_id = sqlc.arg('event_id')::uuid
), dates_dropped AS (
    DELETE FROM event_occurrences o
    WHERE sqlc.arg('set_dates')::boolean AND o.event_id = sqlc.arg('event_id')::uuid
      AND o.id = ANY(sqlc.arg('dropped_dates')::uuid[])
      AND NOT EXISTS (SELECT 1 FROM tier_sales ts WHERE ts.occurrence_id = o.id AND ts.sold > 0)
)
INSERT INTO event_occurrences (event_id, starts_at, ends_at)
SELECT sqlc.arg('event_id')::uuid, (j->>'starts_at')::timestamptz, (j->>'ends_at')::timestamptz
FROM jsonb_array_elements(sqlc.arg('added_dates')::jsonb) AS j
WHERE sqlc.arg('set_dates')::boolean;

-- name: SyncCategories :one
-- Makes the event's categories exactly the active ones named. Returns how
-- many of the names matched, so the caller can refuse unknown ones.
WITH matched AS (
    SELECT c.id FROM categories c WHERE c.slug = ANY(sqlc.arg('slugs')::text[]) AND c.is_active
), removed AS (
    DELETE FROM event_categories ec
    WHERE ec.event_id = sqlc.arg('event_id') AND ec.category_id NOT IN (SELECT m.id FROM matched m)
), added AS (
    INSERT INTO event_categories (event_id, category_id)
    SELECT sqlc.arg('event_id'), m.id FROM matched m
    ON CONFLICT DO NOTHING
)
SELECT count(*)::integer FROM matched;

-- name: GetEventPage :one
-- Everything the event page shows, in one round trip. The page is about one
-- date: the one asked for, else the next (or current) one, else the last.
WITH chosen AS (
    SELECT o.id, o.starts_at, o.ends_at, o.status
    FROM event_occurrences o
    WHERE o.event_id = sqlc.arg('id')
    ORDER BY
        (o.id = sqlc.narg('date_id')::uuid) IS TRUE DESC,
        (o.status = 'scheduled' AND o.ends_at > now()) DESC,
        CASE WHEN o.status = 'scheduled' AND o.ends_at > now() THEN o.starts_at END ASC,
        o.starts_at DESC
    LIMIT 1
)
SELECT
    e.id, e.organizer_id, e.status, e.name, e.description, e.image_url, e.address, e.city, e.country,
    e.latitude, e.longitude, e.geofence_radius_m, e.starts_at, e.ends_at, e.timezone, e.currency,
    e.recurrence, e.recurrence_interval, e.recurrence_days, e.recurrence_day_of_month, e.recurrence_week_of_month,
    e.recurrence_weekday, e.recurrence_until, e.series_ends_at,
    e.is_paid, e.price_from_kobo, e.capacity, e.fee_mode, e.platform_fee_bps, e.published_at,
    e.cancelled_at, e.cancellation_reason, e.saved_count,
    o.full_name AS organizer_name, o.handle AS organizer_handle, o.avatar_url AS organizer_avatar_url,
    e.venue_id, v.name AS venue_name, v.verified AS venue_verified,
    (SELECT jsonb_build_object('id', c.id, 'startsAt', c.starts_at, 'endsAt', c.ends_at, 'status', c.status) FROM chosen c)::jsonb AS date,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('id', d.id, 'startsAt', d.starts_at, 'endsAt', d.ends_at) ORDER BY d.starts_at)
        FROM (SELECT d.id, d.starts_at, d.ends_at FROM event_occurrences d
              WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()
              ORDER BY d.starts_at LIMIT 30) d), '[]')::jsonb AS upcoming_dates,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object(
            'id', t.id, 'name', t.name, 'description', t.description, 'priceKobo', t.price_kobo,
            'quantity', t.quantity, 'sold', COALESCE(ts.sold, 0),
            'availableFrom', t.available_from, 'availableUntil', t.available_until)
            ORDER BY t.sort_order, t.created_at)
        FROM ticket_tiers t
        LEFT JOIN tier_sales ts ON ts.tier_id = t.id AND ts.occurrence_id = (SELECT c.id FROM chosen c)
        WHERE t.event_id = e.id), '[]')::jsonb AS tiers,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('slug', c.slug, 'name', c.name, 'iconKey', c.icon_key) ORDER BY c.sort_order)
        FROM event_categories ec JOIN categories c ON c.id = ec.category_id WHERE ec.event_id = e.id), '[]')::jsonb AS categories,
    EXISTS (SELECT 1 FROM saved_events s WHERE s.event_id = e.id AND s.user_id = sqlc.narg('viewer_id')::uuid) AS saved,
    EXISTS (SELECT 1 FROM event_staff st WHERE st.event_id = e.id AND st.user_id = sqlc.narg('viewer_id')::uuid) AS is_staff
FROM events e
JOIN users o ON o.id = e.organizer_id
LEFT JOIN venues v ON v.id = e.venue_id
WHERE e.id = sqlc.arg('id');

-- name: EventAccess :one
-- Who the caller is to this event, and what an edit has to respect: the
-- schedule, each tier's best-selling date, and every date with its sales.
SELECT e.organizer_id, e.status, e.starts_at, e.ends_at, e.timezone, e.is_paid, e.latitude, e.longitude,
    e.recurrence, e.recurrence_interval, e.recurrence_days, e.recurrence_day_of_month, e.recurrence_week_of_month,
    e.recurrence_weekday, e.recurrence_until, e.series_ends_at, v.name AS venue_name,
    EXISTS (SELECT 1 FROM event_staff st WHERE st.event_id = e.id AND st.user_id = sqlc.arg('viewer_id')::uuid) AS is_staff,
    EXISTS (SELECT 1 FROM tier_sales ts JOIN ticket_tiers t ON t.id = ts.tier_id WHERE t.event_id = e.id AND ts.sold > 0) AS has_sales,
    EXISTS (SELECT 1 FROM ticket_tiers t WHERE t.event_id = e.id) AS has_tiers,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', t.id,
        'sold', COALESCE((SELECT max(ts.sold) FROM tier_sales ts WHERE ts.tier_id = t.id), 0)))
        FROM ticket_tiers t WHERE t.event_id = e.id), '[]')::jsonb AS tiers,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', d.id, 'startsAt', d.starts_at, 'endsAt', d.ends_at, 'status', d.status,
        'hasSales', EXISTS (SELECT 1 FROM tier_sales ts WHERE ts.occurrence_id = d.id AND ts.sold > 0)) ORDER BY d.starts_at)
        FROM event_occurrences d WHERE d.event_id = e.id), '[]')::jsonb AS dates
FROM events e LEFT JOIN venues v ON v.id = e.venue_id
WHERE e.id = sqlc.arg('id')
FOR UPDATE OF e;

-- name: PublishEvent :execrows
UPDATE events SET status = 'published', published_at = now(), updated_at = now()
WHERE id = $1 AND status = 'draft' AND series_ends_at > now();

-- name: DeleteEvent :execrows
-- Only while nobody holds a ticket; after that an event is cancelled, with refunds.
DELETE FROM events e
WHERE e.id = $1 AND NOT EXISTS (
    SELECT 1 FROM tier_sales ts JOIN ticket_tiers t ON t.id = ts.tier_id WHERE t.event_id = e.id AND ts.sold > 0);

-- name: CancelDate :one
-- Calls off one date of a series. A date people hold tickets for needs its
-- refunds first (door milestone), so it is refused here.
WITH target AS (
    SELECT d.id FROM event_occurrences d
    WHERE d.id = sqlc.arg('date_id') AND d.event_id = sqlc.arg('event_id') AND d.status = 'scheduled'
), sales AS (
    SELECT EXISTS (SELECT 1 FROM tier_sales ts JOIN target ON ts.occurrence_id = target.id WHERE ts.sold > 0) AS sold_any
), cancelled AS (
    UPDATE event_occurrences d SET status = 'cancelled', cancelled_at = now()
    FROM target WHERE d.id = target.id AND NOT (SELECT sold_any FROM sales)
    RETURNING d.id
)
SELECT EXISTS (SELECT 1 FROM target) AS found, (SELECT sold_any FROM sales) AS has_sales, EXISTS (SELECT 1 FROM cancelled) AS cancelled;

-- name: RefreshSeriesEnd :exec
-- When the last date still on ends. With every date called off, the event
-- keeps its last end so it reads as over.
UPDATE events e SET series_ends_at = COALESCE(
    (SELECT max(d.ends_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled'),
    (SELECT max(d.ends_at) FROM event_occurrences d WHERE d.event_id = e.id),
    e.series_ends_at)
WHERE e.id = $1;

-- name: SeriesToExtend :many
-- Open series whose stored dates run out within the horizon.
SELECT e.id, e.starts_at, e.ends_at, e.timezone, e.recurrence, e.recurrence_interval, e.recurrence_days,
    e.recurrence_day_of_month, e.recurrence_week_of_month, e.recurrence_weekday, e.recurrence_until, e.occurrences_through
FROM events e
WHERE e.recurrence <> 'none' AND e.status <> 'cancelled'
  AND e.occurrences_through < sqlc.arg('horizon')::timestamptz
  AND (e.recurrence_until IS NULL OR e.recurrence_until >= e.occurrences_through::date)
ORDER BY e.occurrences_through
LIMIT 500;

-- name: ExtendSeries :exec
-- Adds the dates past what was stored, and moves the horizon on.
WITH added AS (
    INSERT INTO event_occurrences (event_id, starts_at, ends_at)
    SELECT sqlc.arg('event_id')::uuid, (j->>'starts_at')::timestamptz, (j->>'ends_at')::timestamptz
    FROM jsonb_array_elements(sqlc.arg('dates')::jsonb) AS j
    RETURNING ends_at
)
UPDATE events e SET
    occurrences_through = sqlc.arg('through')::timestamptz,
    series_ends_at = greatest(e.series_ends_at, COALESCE((SELECT max(a.ends_at) FROM added a), e.series_ends_at))
WHERE e.id = sqlc.arg('event_id')::uuid;

-- name: ListStaff :many
SELECT u.id, u.full_name, u.handle, u.avatar_url, s.role, s.created_at AS added_at
FROM event_staff s JOIN users u ON u.id = s.user_id
WHERE s.event_id = $1 AND u.deleted_at IS NULL
ORDER BY s.created_at;

-- name: AddStaff :one
-- Only a real, live account, never the organizer, and never across a block.
WITH target AS (
    SELECT u.id FROM users u
    WHERE u.id = sqlc.arg('user_id')::uuid AND u.deleted_at IS NULL AND u.id <> sqlc.arg('organizer_id')::uuid
      AND NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = u.id AND b.blocked_id = sqlc.arg('organizer_id')::uuid)
             OR (b.blocker_id = sqlc.arg('organizer_id')::uuid AND b.blocked_id = u.id))
), added AS (
    INSERT INTO event_staff (event_id, user_id, added_by)
    SELECT sqlc.arg('event_id')::uuid, target.id, sqlc.arg('organizer_id')::uuid FROM target
    WHERE (SELECT count(*) FROM event_staff es WHERE es.event_id = sqlc.arg('event_id')::uuid) < sqlc.arg('max_staff')::integer
    ON CONFLICT DO NOTHING
    RETURNING user_id
)
SELECT EXISTS (SELECT 1 FROM target) AS found,
       EXISTS (SELECT 1 FROM added) AS added,
       EXISTS (SELECT 1 FROM event_staff es WHERE es.event_id = sqlc.arg('event_id')::uuid AND es.user_id = sqlc.arg('user_id')::uuid) AS already;

-- name: RemoveStaff :execrows
DELETE FROM event_staff WHERE event_id = $1 AND user_id = $2;

-- name: SaveEvent :execrows
-- Drafts can't be saved: to everyone but their team they don't exist.
INSERT INTO saved_events (user_id, event_id)
SELECT sqlc.arg('user_id'), e.id FROM events e WHERE e.id = sqlc.arg('event_id') AND e.status <> 'draft'
ON CONFLICT DO NOTHING;

-- name: UnsaveEvent :exec
DELETE FROM saved_events WHERE user_id = $1 AND event_id = $2;

-- name: SavedState :one
SELECT e.saved_count,
    EXISTS (SELECT 1 FROM saved_events s WHERE s.user_id = sqlc.arg('user_id') AND s.event_id = e.id) AS saved
FROM events e WHERE e.id = sqlc.arg('event_id') AND e.status <> 'draft';

-- name: ListSaved :many
-- Newest saves first, a page at a time from a (saved_at, event id) cursor.
SELECT e.id, e.status, e.name, e.image_url, COALESCE(nx.starts_at, e.starts_at)::timestamptz AS starts_at,
    COALESCE(nx.ends_at, e.ends_at)::timestamptz AS ends_at, COALESCE(nx.id::text, '')::text AS date_id, e.recurrence, e.timezone, e.address, e.city,
    e.is_paid, e.price_from_kobo, e.currency, v.name AS venue_name, s.created_at AS saved_at
FROM saved_events s
JOIN events e ON e.id = s.event_id
LEFT JOIN venues v ON v.id = e.venue_id
LEFT JOIN LATERAL (
    SELECT d.id, d.starts_at, d.ends_at FROM event_occurrences d
    WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()
    ORDER BY d.starts_at LIMIT 1) nx ON true
WHERE s.user_id = sqlc.arg('user_id') AND e.status <> 'draft'
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (s.created_at, s.event_id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY s.created_at DESC, s.event_id DESC
LIMIT sqlc.arg('row_limit');

-- name: ListHosting :many
-- The caller's own events and the ones they staff. Upcoming lists by next
-- date, soonest first; past lists by when the series ended, latest first.
SELECT e.id, e.status, e.name, e.image_url, COALESCE(nx.starts_at, e.starts_at)::timestamptz AS starts_at,
    COALESCE(nx.ends_at, e.ends_at)::timestamptz AS ends_at, COALESCE(nx.id::text, '')::text AS date_id, e.recurrence, e.series_ends_at,
    e.timezone, e.address, e.city, e.is_paid, e.price_from_kobo, e.currency, v.name AS venue_name,
    (e.organizer_id = sqlc.arg('user_id')::uuid) AS is_organizer,
    (CASE WHEN sqlc.arg('upcoming')::boolean THEN COALESCE(nx.starts_at, e.starts_at) ELSE e.series_ends_at END)::timestamptz AS sort_at
FROM events e
LEFT JOIN venues v ON v.id = e.venue_id
LEFT JOIN LATERAL (
    SELECT d.id, d.starts_at, d.ends_at FROM event_occurrences d
    WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()
    ORDER BY d.starts_at LIMIT 1) nx ON true
WHERE (e.organizer_id = sqlc.arg('user_id')::uuid
       OR EXISTS (SELECT 1 FROM event_staff st WHERE st.event_id = e.id AND st.user_id = sqlc.arg('user_id')::uuid))
  AND CASE WHEN sqlc.arg('upcoming')::boolean THEN e.series_ends_at > now() ELSE e.series_ends_at <= now() END
  AND (sqlc.narg('after_at')::timestamptz IS NULL
       OR (sqlc.arg('upcoming')::boolean
           AND (COALESCE(nx.starts_at, e.starts_at), e.id) > (sqlc.narg('after_at')::timestamptz, sqlc.narg('after_id')::uuid))
       OR (NOT sqlc.arg('upcoming')::boolean
           AND (e.series_ends_at, e.id) < (sqlc.narg('after_at')::timestamptz, sqlc.narg('after_id')::uuid)))
ORDER BY
    CASE WHEN sqlc.arg('upcoming')::boolean THEN COALESCE(nx.starts_at, e.starts_at) END ASC,
    CASE WHEN sqlc.arg('upcoming')::boolean THEN e.id END ASC,
    CASE WHEN NOT sqlc.arg('upcoming')::boolean THEN e.series_ends_at END DESC,
    CASE WHEN NOT sqlc.arg('upcoming')::boolean THEN e.id END DESC
LIMIT sqlc.arg('row_limit');

-- name: HostingBlockers :one
-- Published events of theirs with dates still to come: an account can't be
-- deleted out from under people holding tickets.
SELECT count(*)::integer FROM events
WHERE organizer_id = $1 AND status = 'published' AND series_ends_at > now();
