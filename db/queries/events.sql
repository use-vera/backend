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
    is_paid, price_from_kobo, capacity, platform_fee_bps, platform_fee_flat_kobo, fee_mode, door_opens_minutes,
    resale_enabled, resale_allow_bids, resale_max_markup_pct, resale_bid_window_hours, published_at
) VALUES (
    sqlc.arg('organizer_id'), sqlc.narg('venue_id'), sqlc.arg('status'), sqlc.arg('name'), sqlc.arg('description'),
    sqlc.arg('image_url'), sqlc.arg('address'), sqlc.arg('city'), sqlc.arg('country'),
    sqlc.arg('latitude'), sqlc.arg('longitude'), sqlc.arg('geofence_radius_m'), sqlc.arg('starts_at'), sqlc.arg('ends_at'),
    sqlc.arg('timezone'), sqlc.arg('recurrence'), sqlc.arg('recurrence_interval'), sqlc.arg('recurrence_days'),
    sqlc.narg('recurrence_day_of_month'), sqlc.narg('recurrence_week_of_month'), sqlc.narg('recurrence_weekday'),
    sqlc.narg('recurrence_until'), sqlc.narg('occurrences_through'), sqlc.arg('series_ends_at'),
    sqlc.arg('is_paid'), sqlc.arg('price_from_kobo'), sqlc.arg('capacity'),
    sqlc.arg('platform_fee_bps'), sqlc.arg('platform_fee_flat_kobo'), sqlc.arg('fee_mode'), sqlc.arg('door_opens_minutes'),
    sqlc.arg('resale_enabled'), sqlc.arg('resale_allow_bids'), sqlc.arg('resale_max_markup_pct'), sqlc.arg('resale_bid_window_hours'),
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
        door_opens_minutes = COALESCE(sqlc.narg('door_opens_minutes'), ev.door_opens_minutes),
        resale_enabled = COALESCE(sqlc.narg('resale_enabled'), ev.resale_enabled),
        resale_allow_bids = COALESCE(sqlc.narg('resale_allow_bids'), ev.resale_allow_bids),
        resale_max_markup_pct = COALESCE(sqlc.narg('resale_max_markup_pct'), ev.resale_max_markup_pct),
        resale_bid_window_hours = COALESCE(sqlc.narg('resale_bid_window_hours'), ev.resale_bid_window_hours),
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
, told AS (
    -- Ticket holders hear about changes to a live event (the worker emails
    -- them, a few edits in a row going out as one message).
    INSERT INTO event_updates (event_id, kind, message, author_id)
    SELECT c.id, 'changed', sqlc.narg('change_message')::text, sqlc.narg('author_id')::uuid
    FROM changed c JOIN events ev ON ev.id = c.id
    WHERE sqlc.narg('change_message')::text IS NOT NULL AND ev.status = 'published'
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
        COALESCE((j->>'presale')::boolean, false) AS presale,
        (j->>'sort_order')::integer AS sort_order
    FROM jsonb_array_elements(sqlc.arg('tiers')::jsonb) AS j
    WHERE sqlc.arg('set_tiers')::boolean
), tiers_removed AS (
    DELETE FROM ticket_tiers tt
    WHERE sqlc.arg('set_tiers')::boolean AND tt.event_id = sqlc.arg('event_id')::uuid
      AND tt.id NOT IN (SELECT i.id FROM tier_input i WHERE i.id IS NOT NULL)
      AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.tier_id = tt.id)
), tiers_updated AS (
    UPDATE ticket_tiers tt SET
        name = i.name, description = i.description, price_kobo = i.price_kobo, quantity = i.quantity,
        available_from = i.available_from, available_until = i.available_until, sort_order = i.sort_order, presale = i.presale
    FROM tier_input i
    WHERE tt.id = i.id AND tt.event_id = sqlc.arg('event_id')::uuid
), tiers_added AS (
    INSERT INTO ticket_tiers (event_id, name, description, price_kobo, quantity, available_from, available_until, sort_order, presale)
    SELECT sqlc.arg('event_id')::uuid, i.name, i.description, i.price_kobo, i.quantity, i.available_from, i.available_until, i.sort_order, i.presale
    FROM tier_input i WHERE i.id IS NULL
), dates_moved AS (
    UPDATE event_occurrences o SET starts_at = (j->>'starts_at')::timestamptz, ends_at = (j->>'ends_at')::timestamptz
    FROM jsonb_array_elements(sqlc.arg('moved_dates')::jsonb) AS j
    WHERE sqlc.arg('set_dates')::boolean AND o.id = (j->>'id')::uuid AND o.event_id = sqlc.arg('event_id')::uuid
), dates_dropped AS (
    DELETE FROM event_occurrences o
    WHERE sqlc.arg('set_dates')::boolean AND o.event_id = sqlc.arg('event_id')::uuid
      AND o.id = ANY(sqlc.arg('dropped_dates')::uuid[])
      AND NOT EXISTS (SELECT 1 FROM orders od WHERE od.date_id = o.id)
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
    e.latitude, e.longitude, e.geofence_radius_m, e.starts_at, e.ends_at, e.timezone, e.currency, e.door_opens_minutes,
    e.resale_enabled, e.resale_allow_bids, e.resale_max_markup_pct, e.resale_bid_window_hours,
    e.recurrence, e.recurrence_interval, e.recurrence_days, e.recurrence_day_of_month, e.recurrence_week_of_month,
    e.recurrence_weekday, e.recurrence_until, e.series_ends_at,
    e.is_paid, e.price_from_kobo, e.capacity, e.fee_mode, e.platform_fee_bps, e.platform_fee_flat_kobo, e.published_at,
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
            'quantity', t.quantity, 'sold', COALESCE(ts.sold, 0), 'held', COALESCE(ts.held, 0),
            'availableFrom', t.available_from, 'availableUntil', t.available_until, 'presale', t.presale)
            ORDER BY t.sort_order, t.created_at)
        FROM ticket_tiers t
        LEFT JOIN tier_sales ts ON ts.tier_id = t.id AND ts.occurrence_id = (SELECT c.id FROM chosen c)
        WHERE t.event_id = e.id), '[]')::jsonb AS tiers,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('slug', c.slug, 'name', c.name, 'iconKey', c.icon_key) ORDER BY c.sort_order)
        FROM event_categories ec JOIN categories c ON c.id = ec.category_id WHERE ec.event_id = e.id), '[]')::jsonb AS categories,
    EXISTS (SELECT 1 FROM saved_events s WHERE s.event_id = e.id AND s.user_id = sqlc.narg('viewer_id')::uuid) AS saved,
    EXISTS (SELECT 1 FROM event_staff st WHERE st.event_id = e.id AND st.user_id = sqlc.narg('viewer_id')::uuid) AS is_staff,
    e.rating_count, e.rating_total,
    (SELECT jsonb_build_object('rating', r.rating, 'review', r.review, 'updatedAt', r.updated_at)
        FROM event_ratings r WHERE r.event_id = e.id AND r.user_id = sqlc.narg('viewer_id')::uuid)::jsonb AS my_rating,
    COALESCE((
        SELECT jsonb_agg(x.item ORDER BY x.updated_at DESC)
        FROM (SELECT r.updated_at, jsonb_build_object('rating', r.rating, 'review', r.review, 'updatedAt', r.updated_at,
                'person', jsonb_build_object('id', u.id, 'fullName', u.full_name, 'handle', u.handle, 'avatarUrl', u.avatar_url)) AS item
              FROM event_ratings r JOIN users u ON u.id = r.user_id
              WHERE r.event_id = e.id AND r.review <> '' AND u.deleted_at IS NULL
              ORDER BY r.updated_at DESC LIMIT 3) x), '[]')::jsonb AS recent_reviews,
    (SELECT jsonb_build_object('enabled', rm.enabled, 'offsetsMinutes', rm.offsets_minutes)
        FROM event_reminders rm WHERE rm.event_id = e.id AND rm.user_id = sqlc.narg('viewer_id')::uuid)::jsonb AS reminder,
    (SELECT count(*) FROM tickets k WHERE k.holder_id = sqlc.narg('viewer_id')::uuid AND k.date_id = (SELECT c.id FROM chosen c)
        AND k.status IN ('valid', 'used'))::integer AS my_ticket_count,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('id', a.id, 'name', a.name, 'description', a.description, 'priceKobo', a.price_kobo,
            'redemption', a.redemption, 'location', a.location, 'maxPerTicket', a.max_per_ticket,
            'variants', (SELECT jsonb_agg(jsonb_build_object('id', v.id, 'name', v.name,
                'remaining', greatest(v.stock - COALESCE(s.sold, 0) - COALESCE(s.held, 0), 0)) ORDER BY v.sort_order)
                FROM add_on_variants v LEFT JOIN add_on_sales s ON s.variant_id = v.id AND s.date_id = (SELECT c.id FROM chosen c)
                WHERE v.add_on_id = a.id)) ORDER BY a.sort_order)
        FROM add_ons a WHERE a.event_id = e.id AND a.active), '[]')::jsonb AS add_ons,
    -- Only codes the organizer chose to show everyone.
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('code', p.code, 'discountType', p.discount_type, 'discountValue', p.discount_value,
            'appliesTo', p.applies_to, 'endsAt', p.ends_at))
        FROM promo_codes p WHERE p.event_id = e.id AND p.is_public AND p.active
            AND (p.ends_at IS NULL OR p.ends_at > now()) AND (p.max_uses = 0 OR p.uses < p.max_uses)), '[]')::jsonb AS public_promos,
    EXISTS (SELECT 1 FROM waitlist_entries w WHERE w.date_id = (SELECT c.id FROM chosen c) AND w.user_id = sqlc.narg('viewer_id')::uuid) AS on_waitlist,
    -- People the viewer follows who hold a ticket for this date and share
    -- where they go (share_activity), never across a block. Up to 50, with
    -- the count of all of them.
    (SELECT jsonb_build_object('count', count(*),
            'people', COALESCE(jsonb_agg(jsonb_build_object('id', f.id, 'fullName', f.full_name, 'handle', f.handle, 'avatarUrl', f.avatar_url)
                                         ORDER BY f.full_name) FILTER (WHERE f.place <= 50), '[]'::jsonb))
     FROM (SELECT d.*, row_number() OVER (ORDER BY d.full_name, d.id) AS place
           FROM (SELECT DISTINCT fu.id, fu.full_name, fu.handle, fu.avatar_url
                 FROM tickets k
                 JOIN follows fl ON fl.following_id = k.holder_id AND fl.follower_id = sqlc.narg('viewer_id')::uuid
                 JOIN users fu ON fu.id = k.holder_id AND fu.share_activity AND fu.deleted_at IS NULL
                 WHERE k.date_id = (SELECT c.id FROM chosen c) AND k.status IN ('valid', 'used')
                   AND NOT EXISTS (SELECT 1 FROM blocks b WHERE (b.blocker_id = fu.id AND b.blocked_id = sqlc.narg('viewer_id')::uuid)
                                                           OR (b.blocker_id = sqlc.narg('viewer_id')::uuid AND b.blocked_id = fu.id))) d) f
    )::jsonb AS friends_going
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
    -- Any order at all, even an abandoned one, ties the event to its tiers and dates.
    EXISTS (SELECT 1 FROM orders o WHERE o.event_id = e.id) AS has_sales,
    EXISTS (SELECT 1 FROM ticket_tiers t WHERE t.event_id = e.id) AS has_tiers,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', t.id,
        'sold', COALESCE((SELECT max(ts.sold + ts.held) FROM tier_sales ts WHERE ts.tier_id = t.id), 0),
        'ordered', EXISTS (SELECT 1 FROM orders o WHERE o.tier_id = t.id)))
        FROM ticket_tiers t WHERE t.event_id = e.id), '[]')::jsonb AS tiers,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', d.id, 'startsAt', d.starts_at, 'endsAt', d.ends_at, 'status', d.status,
        'hasSales', EXISTS (SELECT 1 FROM orders o WHERE o.date_id = d.id)) ORDER BY d.starts_at)
        FROM event_occurrences d WHERE d.event_id = e.id), '[]')::jsonb AS dates
FROM events e LEFT JOIN venues v ON v.id = e.venue_id
WHERE e.id = sqlc.arg('id')
FOR UPDATE OF e;

-- name: PublishEvent :execrows
UPDATE events SET status = 'published', published_at = now(), updated_at = now()
WHERE id = $1 AND status = 'draft' AND series_ends_at > now();

-- name: UnpublishEvent :execrows
-- Back to draft, only while nobody has bought or started buying a ticket:
-- after that it's cancelled, with refunds. A draft is its organizer's alone.
UPDATE events e SET status = 'draft', published_at = NULL, updated_at = now()
WHERE e.id = $1 AND e.status = 'published'
  AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.event_id = e.id AND o.status IN ('pending', 'paid', 'refund_due', 'refunded'))
  AND NOT EXISTS (SELECT 1 FROM tier_sales ts JOIN event_occurrences d ON d.id = ts.occurrence_id
                  WHERE d.event_id = e.id AND (ts.sold > 0 OR ts.held > 0));

-- name: DeleteEvent :execrows
-- Only while nobody holds a ticket; after that an event is cancelled, with refunds.
DELETE FROM events e
WHERE e.id = $1 AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.event_id = e.id);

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
       EXISTS (SELECT 1 FROM event_staff es WHERE es.event_id = sqlc.arg('event_id')::uuid AND es.user_id = sqlc.arg('user_id')::uuid) AS already,
       -- For telling the new staff member who added them, and to what.
       (SELECT e.name FROM events e WHERE e.id = sqlc.arg('event_id')::uuid)::text AS event_name,
       (SELECT o.full_name FROM users o WHERE o.id = sqlc.arg('organizer_id')::uuid)::text AS organizer_name;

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
-- Upcoming: events with a date still to come; past: the rest.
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
  AND (nx.id IS NOT NULL) = sqlc.arg('upcoming')::boolean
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
    -- Tickets sold and on offer for the date shown, or across every date
    -- once the series is over.
    COALESCE((SELECT sum(ts.sold) FROM tier_sales ts JOIN event_occurrences o ON o.id = ts.occurrence_id
              WHERE o.event_id = e.id AND (nx.id IS NULL OR o.id = nx.id)), 0)::integer AS sold,
    (COALESCE((SELECT sum(t.quantity) FROM ticket_tiers t WHERE t.event_id = e.id), 0)
     * CASE WHEN nx.id IS NULL THEN GREATEST((SELECT count(*) FROM event_occurrences o WHERE o.event_id = e.id AND o.status = 'scheduled'), 1)
            ELSE 1 END)::integer AS capacity,
    (CASE WHEN sqlc.arg('upcoming')::boolean THEN COALESCE(nx.starts_at, e.starts_at) ELSE e.series_ends_at END)::timestamptz AS sort_at
FROM events e
LEFT JOIN venues v ON v.id = e.venue_id
LEFT JOIN LATERAL (
    SELECT d.id, d.starts_at, d.ends_at FROM event_occurrences d
    WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()
    ORDER BY d.starts_at LIMIT 1) nx ON true
WHERE (e.organizer_id = sqlc.arg('user_id')::uuid
       OR (e.status <> 'draft' AND EXISTS (SELECT 1 FROM event_staff st WHERE st.event_id = e.id AND st.user_id = sqlc.arg('user_id')::uuid)))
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

-- name: RateEvent :one
-- Only for a date of this event that has ended, never by its organizer,
-- and never on a draft. Rating again replaces the earlier rating.
INSERT INTO event_ratings (event_id, user_id, date_id, rating, review)
SELECT e.id, sqlc.arg('user_id')::uuid, d.id, sqlc.arg('rating')::smallint, sqlc.arg('review')::text
FROM events e
JOIN event_occurrences d ON d.event_id = e.id AND d.id = sqlc.arg('date_id')::uuid AND d.ends_at < now()
WHERE e.id = sqlc.arg('event_id')::uuid AND e.status <> 'draft' AND e.organizer_id <> sqlc.arg('user_id')::uuid
ON CONFLICT (event_id, user_id) DO UPDATE SET
    rating = EXCLUDED.rating, review = EXCLUDED.review, date_id = EXCLUDED.date_id, updated_at = now()
RETURNING rating, review, updated_at;

-- name: DeleteRating :execrows
DELETE FROM event_ratings WHERE event_id = $1 AND user_id = $2;

-- name: ListReviews :many
-- Everything people said, newest first, a page at a time.
SELECT r.rating, r.review, r.updated_at, u.id AS user_id, u.full_name, u.handle, u.avatar_url
FROM event_ratings r
JOIN users u ON u.id = r.user_id
JOIN events e ON e.id = r.event_id
WHERE r.event_id = sqlc.arg('event_id') AND e.status <> 'draft' AND u.deleted_at IS NULL
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (r.updated_at, r.user_id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY r.updated_at DESC, r.user_id DESC
LIMIT sqlc.arg('row_limit');

-- name: SetReminder :one
INSERT INTO event_reminders (event_id, user_id, enabled, offsets_minutes)
SELECT e.id, sqlc.arg('user_id')::uuid, sqlc.arg('enabled')::boolean, sqlc.arg('offsets_minutes')::integer[]
FROM events e WHERE e.id = sqlc.arg('event_id')::uuid AND e.status <> 'draft'
ON CONFLICT (event_id, user_id) DO UPDATE SET
    enabled = EXCLUDED.enabled, offsets_minutes = EXCLUDED.offsets_minutes, updated_at = now()
RETURNING enabled, offsets_minutes;

-- name: SuggestVenues :many
-- Places a host may mean while typing an address: name matches, verified
-- first, then nearest the point they're looking at (when given), with how
-- many events have used each.
SELECT v.id, v.name, v.latitude, v.longitude, v.verified,
    (SELECT count(*) FROM events e WHERE e.venue_id = v.id AND e.status <> 'draft')::integer AS events_held
FROM venues v
WHERE v.normalized_name ILIKE sqlc.arg('pattern')::text
ORDER BY v.verified DESC,
    CASE WHEN sqlc.narg('lat')::float8 IS NULL THEN 0
         ELSE ST_Distance(v.location, ST_SetSRID(ST_MakePoint(sqlc.narg('lng')::float8, sqlc.narg('lat')::float8), 4326)::geography) END,
    similarity(v.normalized_name, sqlc.arg('term')::text) DESC
LIMIT 8;

-- name: ClaimEventToAnnounce :one
-- One newly published event whose host's followers haven't been told, marked
-- as told in the same statement. Only recent ones: if the worker was down
-- for days, old news stays quiet.
UPDATE events e SET followers_told_at = now()
FROM users h
WHERE e.id = (SELECT x.id FROM events x
              WHERE x.status = 'published' AND x.followers_told_at IS NULL
                AND x.published_at > now() - interval '1 day' AND x.series_ends_at > now()
              ORDER BY x.published_at LIMIT 1 FOR UPDATE SKIP LOCKED)
  AND h.id = e.organizer_id
RETURNING e.id, e.name, e.organizer_id, h.full_name AS host_name, e.city, e.timezone,
    COALESCE((SELECT min(d.starts_at) FROM event_occurrences d
              WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()), e.starts_at)::timestamptz AS next_starts_at;

-- name: HostFollowers :many
SELECT f.follower_id FROM follows f JOIN users u ON u.id = f.follower_id AND u.deleted_at IS NULL
WHERE f.following_id = sqlc.arg('host_id')::uuid;
