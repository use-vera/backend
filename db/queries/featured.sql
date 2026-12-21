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
-- organizer's own places are already on that day. booked: the event asked
-- about has the day, paid for; one still being paid for can be tried again.
SELECT f.format, g.d::date AS day, GREATEST(f.places_per_day - COALESCE(t.taken, 0), 0)::integer AS places_left,
    (SELECT count(*) FROM featured_slots s JOIN featured_bookings b ON b.id = s.booking_id
     WHERE s.format = f.format AND s.day = g.d::date AND b.organizer_id = sqlc.arg('organizer_id')::uuid)::integer AS mine,
    EXISTS (SELECT 1 FROM featured_slots s JOIN featured_bookings b ON b.id = s.booking_id AND b.status = 'paid'
            WHERE s.format = f.format AND s.day = g.d::date AND s.event_id = sqlc.narg('event_id')::uuid
              AND b.organizer_id = sqlc.arg('organizer_id')::uuid)::boolean AS booked
FROM ad_formats f
CROSS JOIN generate_series(sqlc.arg('first_day')::date, sqlc.arg('first_day')::date + (sqlc.arg('days')::integer - 1), interval '1 day') AS g(d)
LEFT JOIN featured_days t ON t.format = f.format AND t.day = g.d::date
ORDER BY f.format DESC, g.d;

-- name: CreateBooking :one
INSERT INTO featured_bookings (event_id, organizer_id, first_day, days, amount_kobo, payment_reference, expires_at,
    formats, banner_upload_id, banner_url, banner_kobo, review)
VALUES (sqlc.arg('event_id'), sqlc.arg('organizer_id'), sqlc.arg('first_day'), sqlc.arg('days'), sqlc.arg('amount_kobo'),
    sqlc.arg('payment_reference'), sqlc.arg('expires_at'), sqlc.arg('formats')::text[], sqlc.narg('banner_upload_id'), sqlc.narg('banner_url'), sqlc.arg('banner_kobo'),
    sqlc.narg('review'))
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
SELECT sqlc.embed(b), e.name AS event_name, e.image_url AS event_image_url, e.status AS event_status,
    COALESCE((SELECT max(d.ends_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled'), e.ends_at)::timestamptz AS event_ends_at,
    COALESCE((SELECT min(d.starts_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()), e.starts_at)::timestamptz AS event_starts_at,
    e.city AS event_city,
    COALESCE(t.views, 0)::bigint AS views, COALESCE(t.clicks, 0)::bigint AS clicks,
    COALESCE(came.visits, 0)::bigint AS visits, COALESCE(sold.purchases, 0)::bigint AS purchases,
    COALESCE(sold.tickets, 0)::bigint AS tickets_sold, COALESCE(sold.kobo, 0)::bigint AS sales_kobo
FROM featured_bookings b JOIN events e ON e.id = b.event_id
LEFT JOIN LATERAL (SELECT sum(s.views) AS views, sum(s.clicks) AS clicks FROM ad_stats s WHERE s.booking_id = b.id) t ON true
LEFT JOIN LATERAL (SELECT count(DISTINCT COALESCE(v.user_id, v.visitor)) AS visits FROM ad_visits v WHERE v.booking_id = b.id) came ON true
LEFT JOIN LATERAL (SELECT count(*) AS purchases, sum(a.quantity) AS tickets, sum(a.total_kobo) AS kobo FROM ad_sales a WHERE a.booking_id = b.id) sold ON true
WHERE b.organizer_id = sqlc.arg('organizer_id')::uuid AND b.status NOT IN ('expired', 'cancelled')
  AND (sqlc.narg('booking_id')::uuid IS NULL OR b.id = sqlc.narg('booking_id')::uuid)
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

-- name: AdsForTeam :many
-- What the team looks at: every paid booking, with its event, its organizer
-- and how it has done. Ones waiting for review come soonest first.
SELECT sqlc.embed(b), e.name AS event_name, e.image_url AS event_image_url, e.status AS event_status, e.city AS event_city,
    u.full_name AS organizer_name, u.email AS organizer_email, r.full_name AS reviewer_name,
    COALESCE(t.views, 0)::bigint AS views, COALESCE(t.clicks, 0)::bigint AS clicks,
    COALESCE(came.visits, 0)::bigint AS visits, COALESCE(sold.purchases, 0)::bigint AS purchases,
    COALESCE(sold.tickets, 0)::bigint AS tickets_sold, COALESCE(sold.kobo, 0)::bigint AS sales_kobo
FROM featured_bookings b
JOIN events e ON e.id = b.event_id
JOIN users u ON u.id = b.organizer_id
LEFT JOIN users r ON r.id = b.reviewed_by
LEFT JOIN LATERAL (SELECT sum(s.views) AS views, sum(s.clicks) AS clicks FROM ad_stats s WHERE s.booking_id = b.id) t ON true
LEFT JOIN LATERAL (SELECT count(DISTINCT COALESCE(v.user_id, v.visitor)) AS visits FROM ad_visits v WHERE v.booking_id = b.id) came ON true
LEFT JOIN LATERAL (SELECT count(*) AS purchases, sum(a.quantity) AS tickets, sum(a.total_kobo) AS kobo FROM ad_sales a WHERE a.booking_id = b.id) sold ON true
WHERE b.status IN ('paid', 'refund_due', 'refunded')
  AND (sqlc.narg('booking_id')::uuid IS NULL OR b.id = sqlc.narg('booking_id')::uuid)
  AND CASE sqlc.arg('showing')::text
        WHEN 'waiting' THEN b.status = 'paid' AND b.review = 'waiting' AND b.refund_state IS NULL
        WHEN 'live' THEN b.status = 'paid' AND b.first_day <= sqlc.arg('today')::date AND b.first_day + b.days > sqlc.arg('today')::date
             AND ('featured' = ANY (b.formats) OR b.review = 'approved')
        WHEN 'scheduled' THEN b.status = 'paid' AND b.first_day > sqlc.arg('today')::date AND ('featured' = ANY (b.formats) OR b.review = 'approved')
        WHEN 'ended' THEN b.status = 'paid' AND b.first_day + b.days <= sqlc.arg('today')::date
        ELSE true
      END
ORDER BY CASE WHEN sqlc.arg('showing')::text = 'waiting' THEN b.first_day END, b.created_at DESC
LIMIT 200;

-- name: AdTotals :one
SELECT count(*) FILTER (WHERE b.review = 'waiting' AND b.refund_state IS NULL)::integer AS waiting,
    count(*) FILTER (WHERE b.review = 'approved' AND b.first_day <= sqlc.arg('today')::date AND b.first_day + b.days > sqlc.arg('today')::date)::integer AS live_banners,
    count(*) FILTER (WHERE 'featured' = ANY (b.formats) AND b.first_day <= sqlc.arg('today')::date AND b.first_day + b.days > sqlc.arg('today')::date)::integer AS live_featured,
    COALESCE(sum(b.amount_kobo - b.refund_kobo) FILTER (WHERE (b.paid_at AT TIME ZONE 'Africa/Lagos')::date >= date_trunc('month', sqlc.arg('today')::date)), 0)::bigint AS month_kobo
FROM featured_bookings b WHERE b.status = 'paid';

-- name: ReviewBanner :one
-- The team's answer. Not once the money is on its way back.
UPDATE featured_bookings b SET review = sqlc.arg('review')::text, review_note = sqlc.arg('note')::text,
    reviewed_by = sqlc.arg('reviewer_id')::uuid, reviewed_at = now()
FROM events e
WHERE b.id = sqlc.arg('booking_id')::uuid AND b.status = 'paid' AND b.review IS NOT NULL AND b.refund_state IS NULL AND e.id = b.event_id
RETURNING b.organizer_id, b.event_id, b.first_day, e.name AS event_name;

-- name: ReplaceBanner :one
-- A new picture from the organizer: back to waiting. Not for one that's
-- already approved, or whose run is over.
UPDATE featured_bookings SET banner_upload_id = sqlc.arg('upload_id')::uuid, banner_url = sqlc.arg('banner_url')::text,
    review = 'waiting', reviewed_by = NULL, reviewed_at = NULL
WHERE id = sqlc.arg('booking_id')::uuid AND organizer_id = sqlc.arg('organizer_id')::uuid AND status = 'paid'
  AND review IN ('waiting', 'refused') AND refund_state IS NULL AND first_day + days > sqlc.arg('today')::date
RETURNING *;

-- name: GiveBackBanner :one
-- An organizer whose banner was refused takes their money back instead.
UPDATE featured_bookings SET refund_state = 'due', refund_kobo = banner_kobo
WHERE id = sqlc.arg('booking_id')::uuid AND organizer_id = sqlc.arg('organizer_id')::uuid AND status = 'paid'
  AND review = 'refused' AND refund_state IS NULL
RETURNING *;

-- name: GiveBackUnshownBanners :many
-- Paid banners whose run ended without them ever being approved.
UPDATE featured_bookings b SET refund_state = 'due', refund_kobo = b.banner_kobo
FROM events e
WHERE b.id IN (SELECT x.id FROM featured_bookings x
               WHERE x.status = 'paid' AND x.review IN ('waiting', 'refused') AND x.refund_state IS NULL AND x.first_day + x.days <= sqlc.arg('today')::date
               LIMIT 100 FOR UPDATE SKIP LOCKED)
  AND e.id = b.event_id
RETURNING b.id, b.organizer_id, b.event_id, b.refund_kobo, e.name AS event_name;

-- name: ReleaseBannerDays :exec
WITH gone AS (
    DELETE FROM featured_slots WHERE booking_id = sqlc.arg('booking_id')::uuid AND format = 'banner' RETURNING day
)
UPDATE featured_days f SET taken = greatest(f.taken - 1, 0) FROM gone WHERE f.format = 'banner' AND f.day = gone.day;

-- name: BannerRefundsDue :many
UPDATE featured_bookings SET refund_attempts = refund_attempts + 1
WHERE id IN (SELECT b.id FROM featured_bookings b WHERE b.refund_state = 'due' AND b.refund_attempts < 8 LIMIT 20 FOR UPDATE SKIP LOCKED)
RETURNING id, payment_reference, refund_kobo, currency;

-- name: BannerRefunded :exec
-- The money was counted as Vera's when it was paid, so it leaves Vera now.
-- What Paystack kept stays Vera's cost.
WITH done AS (
    UPDATE featured_bookings SET refund_state = 'sent' WHERE id = sqlc.arg('booking_id')::uuid AND refund_state = 'due'
    RETURNING id, event_id, refund_kobo, currency
)
INSERT INTO ledger_entries (txn_id, from_account, to_account, amount_kobo, currency, kind, event_id, featured_booking_id)
SELECT gen_random_uuid(), 'vera', 'outside', d.refund_kobo, d.currency, 'refund', d.event_id, d.id
FROM done d WHERE d.refund_kobo > 0;

-- name: TeamEmails :many
SELECT email::text FROM users WHERE is_admin AND deleted_at IS NULL;

-- name: BannerToReview :one
SELECT e.name AS event_name, u.full_name AS organizer_name FROM featured_bookings b
JOIN events e ON e.id = b.event_id JOIN users u ON u.id = b.organizer_id WHERE b.id = $1;

-- name: SaveAdFormat :execrows
UPDATE ad_formats SET places_per_day = sqlc.arg('places_per_day'), on_sale = sqlc.arg('on_sale'), updated_at = now()
WHERE format = sqlc.arg('format');

-- name: ClearAdPrices :exec
DELETE FROM ad_prices WHERE format = $1;

-- name: SaveAdPrices :exec
INSERT INTO ad_prices (format, days, price_kobo)
SELECT sqlc.arg('format')::text, p.days, p.price_kobo FROM jsonb_to_recordset(sqlc.arg('prices')::jsonb) AS p (days integer, price_kobo bigint);

-- name: AddVisit :exec
-- Someone reached the event's page through its ad. Only for a place showing
-- today, never its own organizer, and once a person a day.
INSERT INTO ad_visits (booking_id, format, visitor, day, user_id)
SELECT s.booking_id, s.format, sqlc.arg('visitor')::uuid, s.day, sqlc.narg('viewer_id')::uuid
FROM featured_slots s JOIN featured_bookings b ON b.id = s.booking_id AND b.status = 'paid' AND (s.format <> 'banner' OR b.review = 'approved')
WHERE s.booking_id = sqlc.arg('ad_id')::uuid AND s.format = sqlc.arg('format')::text AND s.day = (now() AT TIME ZONE 'Africa/Lagos')::date
  AND (sqlc.narg('viewer_id')::uuid IS NULL OR b.organizer_id <> sqlc.narg('viewer_id')::uuid)
ON CONFLICT (booking_id, format, visitor, day) DO UPDATE SET user_id = COALESCE(ad_visits.user_id, excluded.user_id);

-- name: ClaimVisits :exec
-- They signed in after arriving, as people do to buy: the visits they made
-- this week are theirs.
UPDATE ad_visits v SET user_id = sqlc.arg('viewer_id')::uuid
FROM featured_bookings b
WHERE v.visitor = sqlc.arg('visitor')::uuid AND v.user_id IS NULL AND v.visited_at > now() - interval '7 days'
  AND b.id = v.booking_id AND b.organizer_id <> sqlc.arg('viewer_id')::uuid;

-- name: AdFormatResults :many
-- How each format of one ad has done.
SELECT f.format::text AS format,
    COALESCE((SELECT sum(s.views) FROM ad_stats s WHERE s.booking_id = b.id AND s.format = f.format), 0)::bigint AS views,
    COALESCE((SELECT sum(s.clicks) FROM ad_stats s WHERE s.booking_id = b.id AND s.format = f.format), 0)::bigint AS clicks,
    (SELECT count(DISTINCT COALESCE(v.user_id, v.visitor)) FROM ad_visits v WHERE v.booking_id = b.id AND v.format = f.format)::bigint AS visits,
    COALESCE(a.purchases, 0)::bigint AS purchases, COALESCE(a.tickets, 0)::bigint AS tickets_sold, COALESCE(a.kobo, 0)::bigint AS sales_kobo
FROM featured_bookings b CROSS JOIN LATERAL unnest(b.formats) AS f (format)
LEFT JOIN LATERAL (SELECT count(*) AS purchases, sum(x.quantity) AS tickets, sum(x.total_kobo) AS kobo
                   FROM ad_sales x WHERE x.booking_id = b.id AND x.format = f.format) a ON true
WHERE b.id = sqlc.arg('booking_id')::uuid
ORDER BY f.format;

-- name: AdDayResults :many
-- One ad day by day, from its first to today, and on for the week after its
-- last in which it can still bring a sale.
SELECT d.day::date AS day,
    COALESCE((SELECT sum(s.views) FROM ad_stats s WHERE s.booking_id = b.id AND s.day = d.day), 0)::bigint AS views,
    COALESCE((SELECT sum(s.clicks) FROM ad_stats s WHERE s.booking_id = b.id AND s.day = d.day), 0)::bigint AS clicks,
    (SELECT count(DISTINCT COALESCE(v.user_id, v.visitor)) FROM ad_visits v WHERE v.booking_id = b.id AND v.day = d.day)::bigint AS visits,
    (SELECT count(*) FROM ad_sales a WHERE a.booking_id = b.id AND (a.created_at AT TIME ZONE 'Africa/Lagos')::date = d.day)::bigint AS purchases
FROM featured_bookings b
CROSS JOIN LATERAL generate_series(b.first_day, least(b.first_day + b.days + 6, sqlc.arg('today')::date), interval '1 day') AS d (day)
WHERE b.id = sqlc.arg('booking_id')::uuid
ORDER BY 1;

-- name: BannerToRenew :one
-- An approved banner of theirs for the same event: running it again needs no
-- second look.
SELECT banner_url::text AS banner_url, banner_upload_id FROM featured_bookings
WHERE id = sqlc.arg('booking_id')::uuid AND organizer_id = sqlc.arg('organizer_id')::uuid AND event_id = sqlc.arg('event_id')::uuid
  AND status = 'paid' AND review = 'approved' AND banner_url IS NOT NULL;

-- name: AdsStarted :many
-- Runs that are showing, so their organizer hears it once. booked_ahead is
-- false when they paid the same day: they've just been told.
UPDATE featured_bookings b SET started_told_at = now()
FROM events e
WHERE b.id IN (SELECT x.id FROM featured_bookings x
               WHERE x.status = 'paid' AND x.started_told_at IS NULL AND x.first_day <= sqlc.arg('today')::date AND x.first_day + x.days > sqlc.arg('today')::date
                 AND ('featured' = ANY (x.formats) OR x.review = 'approved')
               LIMIT 200 FOR UPDATE SKIP LOCKED)
  AND e.id = b.event_id
RETURNING b.id, b.organizer_id, b.event_id, e.name AS event_name, (b.first_day + b.days - 1)::date AS last_day,
    ((b.paid_at AT TIME ZONE 'Africa/Lagos')::date < b.first_day)::boolean AS booked_ahead;

-- name: AdsEnding :many
-- Runs about to end: the day before their last, or on it for one of a day or
-- two. can_renew says whether the event goes on after.
UPDATE featured_bookings b SET ending_told_at = now()
FROM events e
WHERE b.id IN (SELECT x.id FROM featured_bookings x
               WHERE x.status = 'paid' AND x.ending_told_at IS NULL AND ('featured' = ANY (x.formats) OR x.review = 'approved')
                 AND ((x.days >= 3 AND x.first_day + x.days - 1 = sqlc.arg('today')::date + 1)
                      OR (sqlc.arg('last_days')::boolean AND x.days < 3 AND x.first_day + x.days - 1 = sqlc.arg('today')::date))
               LIMIT 200 FOR UPDATE SKIP LOCKED)
  AND e.id = b.event_id
RETURNING b.id, b.organizer_id, b.event_id, e.name AS event_name, (b.days < 3)::boolean AS ends_today,
    (e.status = 'published' AND (SELECT max(d.ends_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled')
        > (b.first_day + b.days)::timestamp AT TIME ZONE 'Africa/Lagos')::boolean AS can_renew;

-- name: AdsOver :many
-- Runs that have ended, to send their organizer how it went.
UPDATE featured_bookings b SET results_sent_at = now()
FROM users u
WHERE b.id IN (SELECT x.id FROM featured_bookings x
               WHERE x.status = 'paid' AND x.results_sent_at IS NULL AND x.first_day + x.days <= sqlc.arg('today')::date
                 AND ('featured' = ANY (x.formats) OR x.review = 'approved')
               LIMIT 50 FOR UPDATE SKIP LOCKED)
  AND u.id = b.organizer_id
RETURNING b.id, b.organizer_id, b.event_id, u.email::text AS email;
