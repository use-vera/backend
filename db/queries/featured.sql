-- name: FeaturedEvent :one
SELECT e.id, e.organizer_id, e.status, e.name, u.email AS organizer_email,
    COALESCE((SELECT max(d.ends_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled'), e.ends_at)::timestamptz AS last_ends_at
FROM events e JOIN users u ON u.id = e.organizer_id
WHERE e.id = $1;

-- name: Availability :many
-- Places left on each day of a range.
SELECT g.d::date AS day, (sqlc.arg('per_day')::integer - COALESCE(f.taken, 0))::integer AS places_left
FROM generate_series(sqlc.arg('first_day')::date, sqlc.arg('first_day')::date + (sqlc.arg('days')::integer - 1), interval '1 day') AS g(d)
LEFT JOIN featured_days f ON f.day = g.d::date
ORDER BY g.d;

-- name: CreateBooking :one
INSERT INTO featured_bookings (event_id, organizer_id, first_day, days, amount_kobo, payment_reference, expires_at)
VALUES (sqlc.arg('event_id'), sqlc.arg('organizer_id'), sqlc.arg('first_day'), sqlc.arg('days'), sqlc.arg('amount_kobo'),
    sqlc.arg('payment_reference'), sqlc.arg('expires_at'))
RETURNING *;

-- name: TakeDays :execrows
-- Takes one place on each day of a booking. Over the limit, the day's check
-- fails and the whole booking is undone; a day the event already has fails
-- on the slot's key.
WITH days AS (
    SELECT (b.first_day + n)::date AS day, b.event_id, b.id AS booking_id
    FROM featured_bookings b, generate_series(0, b.days - 1) AS n
    WHERE b.id = sqlc.arg('booking_id')::uuid
), counted AS (
    INSERT INTO featured_days (day, taken) SELECT day, 1 FROM days
    ON CONFLICT (day) DO UPDATE SET taken = featured_days.taken + 1
)
INSERT INTO featured_slots (day, event_id, booking_id) SELECT day, event_id, booking_id FROM days;

-- name: ReleaseDays :exec
-- Gives a booking's places back.
WITH gone AS (
    DELETE FROM featured_slots WHERE booking_id = sqlc.arg('booking_id')::uuid RETURNING day
)
UPDATE featured_days f SET taken = greatest(f.taken - 1, 0) FROM gone WHERE f.day = gone.day;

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
