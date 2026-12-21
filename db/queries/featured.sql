-- name: FeaturedEvent :one
SELECT e.id, e.organizer_id, e.status, e.name, u.email AS organizer_email,
    COALESCE((SELECT max(d.ends_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled'), e.ends_at)::timestamptz AS last_ends_at
FROM events e JOIN users u ON u.id = e.organizer_id
WHERE e.id = $1;

-- name: AdFormats :many
-- What's on offer: each format's places a day and what each run costs.
SELECT f.format, f.places_per_day, f.on_sale,
    (SELECT jsonb_agg(jsonb_build_object('days', p.days, 'priceKobo', p.price_kobo) ORDER BY p.days)
     FROM ad_prices p WHERE p.format = f.format)::jsonb AS prices
FROM ad_formats f ORDER BY f.format DESC;

-- name: Availability :many
-- Places left on each day of a range, for each format, and how many of the
-- organizer's own places are already on that day.
SELECT f.format, g.d::date AS day, GREATEST(f.places_per_day - COALESCE(t.taken, 0), 0)::integer AS places_left,
    (SELECT count(*) FROM featured_slots s JOIN featured_bookings b ON b.id = s.booking_id
     WHERE s.format = f.format AND s.day = g.d::date AND b.organizer_id = sqlc.arg('organizer_id')::uuid)::integer AS mine
FROM ad_formats f
CROSS JOIN generate_series(sqlc.arg('first_day')::date, sqlc.arg('first_day')::date + (sqlc.arg('days')::integer - 1), interval '1 day') AS g(d)
LEFT JOIN featured_days t ON t.format = f.format AND t.day = g.d::date
ORDER BY f.format DESC, g.d;

-- name: CreateBooking :one
INSERT INTO featured_bookings (event_id, organizer_id, first_day, days, amount_kobo, payment_reference, expires_at,
    formats, banner_upload_id, banner_url, review)
VALUES (sqlc.arg('event_id'), sqlc.arg('organizer_id'), sqlc.arg('first_day'), sqlc.arg('days'), sqlc.arg('amount_kobo'),
    sqlc.arg('payment_reference'), sqlc.arg('expires_at'), sqlc.arg('formats')::text[], sqlc.narg('banner_upload_id'), sqlc.narg('banner_url'),
    CASE WHEN sqlc.narg('banner_url')::text IS NOT NULL THEN 'waiting' END)
RETURNING *;

-- name: LockOrganizerAds :exec
-- One booking at a time per organizer, so two at once can't both slip under
-- the limit on places. Held until the transaction ends.
SELECT pg_advisory_xact_lock(hashtextextended('ads:' || sqlc.arg('organizer_id')::text, 0));

-- name: OverOrganizerLimit :one
-- Whether a booking would give its organizer more than their share of a
-- format's places on any of its days.
SELECT EXISTS (
    SELECT 1 FROM featured_bookings b
    CROSS JOIN unnest(b.formats) AS f (format)
    CROSS JOIN generate_series(0, b.days - 1) AS n
    WHERE b.id = sqlc.arg('booking_id')::uuid
      AND (SELECT count(*) FROM featured_slots s JOIN featured_bookings o ON o.id = s.booking_id
           WHERE s.format = f.format AND s.day = (b.first_day + n)::date AND o.organizer_id = b.organizer_id) >= sqlc.arg('max_places')::integer
)::boolean;

-- name: TakeDays :one
-- Takes one place for each format on each day of a booking. A full day
-- isn't taken, so taken comes back short of wanted and the caller undoes
-- the lot; a day the event already has fails on the slot's key.
WITH wanted AS (
    SELECT f.format, (b.first_day + n)::date AS day, b.event_id, b.id AS booking_id
    FROM featured_bookings b
    CROSS JOIN unnest(b.formats) AS f (format)
    CROSS JOIN generate_series(0, b.days - 1) AS n
    WHERE b.id = sqlc.arg('booking_id')::uuid
), counted AS (
    INSERT INTO featured_days (format, day, taken) SELECT format, day, 1 FROM wanted ORDER BY format, day
    ON CONFLICT (format, day) DO UPDATE SET taken = featured_days.taken + 1
    WHERE featured_days.taken < (SELECT places_per_day FROM ad_formats a WHERE a.format = featured_days.format)
    RETURNING 1
), placed AS (
    INSERT INTO featured_slots (format, day, event_id, booking_id) SELECT format, day, event_id, booking_id FROM wanted
)
SELECT (SELECT count(*) FROM wanted)::integer AS wanted, (SELECT count(*) FROM counted)::integer AS taken;

-- name: UnpaidOnSameDays :many
-- The organizer's own unpaid bookings holding places this one wants.
SELECT b.id, b.payment_reference, b.authorization_url FROM featured_bookings b
WHERE b.event_id = sqlc.arg('event_id')::uuid AND b.organizer_id = sqlc.arg('organizer_id')::uuid AND b.status = 'pending'
  AND b.formats && sqlc.arg('formats')::text[]
  AND b.first_day <= sqlc.arg('last_day')::date AND b.first_day + b.days > sqlc.arg('first_day')::date;

-- name: ReusableBanner :one
-- A picture from an earlier booking of theirs that was never paid for, so
-- trying again doesn't mean uploading again.
SELECT banner_url::text FROM featured_bookings
WHERE banner_upload_id = sqlc.arg('upload_id')::uuid AND organizer_id = sqlc.arg('organizer_id')::uuid
  AND banner_url IS NOT NULL AND status IN ('cancelled', 'expired', 'pending')
ORDER BY created_at DESC LIMIT 1;

-- name: MyAds :many
-- An organizer's bookings across their events, newest first. Ones that were
-- never paid for are left out.
SELECT sqlc.embed(b), e.name AS event_name, e.image_url AS event_image_url
FROM featured_bookings b JOIN events e ON e.id = b.event_id
WHERE b.organizer_id = sqlc.arg('organizer_id')::uuid AND b.status NOT IN ('expired', 'cancelled')
ORDER BY b.created_at DESC LIMIT 100;

-- name: ReleaseDays :exec
-- Gives a booking's places back.
WITH gone AS (
    DELETE FROM featured_slots WHERE booking_id = sqlc.arg('booking_id')::uuid RETURNING format, day
)
UPDATE featured_days f SET taken = greatest(f.taken - 1, 0) FROM gone WHERE f.format = gone.format AND f.day = gone.day;

-- name: SetBookingPayment :exec
UPDATE featured_bookings SET authorization_url = $2 WHERE id = $1;

-- name: CancelBooking :one
UPDATE featured_bookings SET status = 'cancelled' WHERE id = $1 AND status = 'pending' RETURNING id;

-- name: LockBookingByReference :one
SELECT * FROM featured_bookings WHERE payment_reference = $1 FOR UPDATE;

-- name: GetBooking :one
SELECT * FROM featured_bookings WHERE id = $1 AND organizer_id = $2;

-- name: EventBookings :many
SELECT * FROM featured_bookings WHERE event_id = $1 ORDER BY created_at DESC LIMIT 50;

-- name: MarkBookingPaid :exec
-- Paid: the days are the event's, and the money is Vera's (less what
-- Paystack kept), written to the ledger in the same statement.
WITH paid AS (
    UPDATE featured_bookings SET status = 'paid', paid_at = sqlc.arg('paid_at')::timestamptz,
        processor_fee_kobo = sqlc.arg('processor_fee_kobo')::bigint
    WHERE id = sqlc.arg('booking_id')::uuid AND status IN ('pending', 'expired', 'cancelled')
    RETURNING id, event_id, amount_kobo, processor_fee_kobo, currency
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, to_account, amount_kobo, currency, kind, event_id, featured_booking_id)
SELECT txn.id, x.from_account, x.to_account, x.amount, p.currency, x.kind, p.event_id, p.id
FROM paid p, txn, LATERAL (VALUES
    ('outside', 'vera', p.amount_kobo, 'featured'),
    ('vera', 'paystack_fees', p.processor_fee_kobo, 'processor_fee')
) AS x(from_account, to_account, amount, kind)
WHERE x.amount > 0;

-- name: MarkBookingRefundDue :exec
UPDATE featured_bookings SET status = 'refund_due', processor_fee_kobo = sqlc.arg('processor_fee_kobo')::bigint
WHERE id = sqlc.arg('booking_id')::uuid AND status IN ('pending', 'expired', 'cancelled');

-- name: ExpireBookings :many
-- Bookings nobody paid for in time give their places back.
UPDATE featured_bookings SET status = 'expired'
WHERE id IN (SELECT b.id FROM featured_bookings b WHERE b.status = 'pending' AND b.expires_at < now() LIMIT 500 FOR UPDATE SKIP LOCKED)
RETURNING id;

-- name: RefundsDue :many
UPDATE featured_bookings SET refund_attempts = refund_attempts + 1
WHERE id IN (SELECT b.id FROM featured_bookings b WHERE b.status = 'refund_due' AND b.refund_attempts < 8 LIMIT 20 FOR UPDATE SKIP LOCKED)
RETURNING id, payment_reference, amount_kobo, currency;

-- name: BookingRefunded :exec
-- Money that never bought anything goes back; Vera bears Paystack's fee.
WITH done AS (
    UPDATE featured_bookings SET status = 'refunded' WHERE id = sqlc.arg('booking_id')::uuid AND status = 'refund_due'
    RETURNING id, event_id, processor_fee_kobo, currency
)
INSERT INTO ledger_entries (txn_id, from_account, to_account, amount_kobo, currency, kind, event_id, featured_booking_id)
SELECT gen_random_uuid(), 'vera', 'paystack_fees', d.processor_fee_kobo, d.currency, 'processor_fee', d.event_id, d.id
FROM done d WHERE d.processor_fee_kobo > 0;

-- name: BannersToday :many
-- Today's banners the team approved, for people everywhere, each with its
-- event's next date. The least seen today come first, so every banner gets
-- its share; ties are shuffled.
SELECT b.id AS booking_id, b.banner_url::text AS banner_url, e.id AS event_id, e.name, e.city, e.timezone, v.name AS venue_name, nx.starts_at
FROM featured_slots s
JOIN featured_bookings b ON b.id = s.booking_id AND b.status = 'paid' AND b.review = 'approved'
JOIN events e ON e.id = s.event_id AND e.status = 'published'
CROSS JOIN LATERAL (SELECT d.starts_at FROM event_occurrences d
                    WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()
                    ORDER BY d.starts_at LIMIT 1) nx
LEFT JOIN venues v ON v.id = e.venue_id
LEFT JOIN ad_stats t ON t.day = s.day AND t.booking_id = b.id AND t.format = 'banner'
WHERE s.format = 'banner' AND s.day = (now() AT TIME ZONE 'Africa/Lagos')::date
  AND (sqlc.narg('viewer_id')::uuid IS NULL OR NOT EXISTS (
      SELECT 1 FROM blocks x
      WHERE (x.blocker_id = e.organizer_id AND x.blocked_id = sqlc.narg('viewer_id')::uuid)
         OR (x.blocker_id = sqlc.narg('viewer_id')::uuid AND x.blocked_id = e.organizer_id)))
ORDER BY COALESCE(t.views, 0), random();

-- name: CountAds :execrows
-- Adds what one phone or page saw and opened. Only for places showing today,
-- and never an organizer looking at their own.
INSERT INTO ad_stats (day, booking_id, format, views, clicks)
SELECT s.day, s.booking_id, s.format, i.views, i.clicks
FROM (SELECT r.ad_id, r.format, sum(r.views)::integer AS views, sum(r.clicks)::integer AS clicks
      FROM jsonb_to_recordset(sqlc.arg('seen')::jsonb) AS r (ad_id uuid, format text, views integer, clicks integer)
      GROUP BY r.ad_id, r.format) i
JOIN featured_slots s ON s.booking_id = i.ad_id AND s.format = i.format AND s.day = (now() AT TIME ZONE 'Africa/Lagos')::date
JOIN featured_bookings b ON b.id = s.booking_id AND b.status = 'paid' AND (s.format <> 'banner' OR b.review = 'approved')
WHERE sqlc.narg('viewer_id')::uuid IS NULL OR b.organizer_id <> sqlc.narg('viewer_id')::uuid
ORDER BY s.booking_id, s.format
ON CONFLICT (day, booking_id, format) DO UPDATE SET views = ad_stats.views + excluded.views, clicks = ad_stats.clicks + excluded.clicks;
