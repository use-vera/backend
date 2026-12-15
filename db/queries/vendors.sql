-- ---- Vendors and their catalogue ----

-- name: MyVendor :one
SELECT * FROM vendors WHERE owner_id = $1;

-- name: UpsertVendor :one
INSERT INTO vendors (owner_id, name, bio, city, categories, logo_url, photos, instagram)
VALUES (sqlc.arg('owner_id'), sqlc.arg('name'), sqlc.arg('bio'), sqlc.arg('city'), sqlc.arg('categories')::text[],
    sqlc.arg('logo_url'), sqlc.arg('photos')::text[], sqlc.arg('instagram'))
ON CONFLICT (owner_id) DO UPDATE SET name = EXCLUDED.name, bio = EXCLUDED.bio, city = EXCLUDED.city,
    categories = EXCLUDED.categories, logo_url = EXCLUDED.logo_url, photos = EXCLUDED.photos,
    instagram = EXCLUDED.instagram, updated_at = now()
RETURNING *;

-- name: VendorProfile :one
-- A vendor as organisers see it, with how many events they've had a stall
-- at and whether this organiser has shortlisted them.
SELECT v.*,
    (SELECT count(*) FROM stalls s WHERE s.vendor_id = v.id AND s.status = 'confirmed')::integer AS stalls_count,
    EXISTS (SELECT 1 FROM vendor_shortlists l WHERE l.vendor_id = v.id AND l.organizer_id = sqlc.arg('viewer_id')::uuid) AS shortlisted
FROM vendors v WHERE v.id = sqlc.arg('id')::uuid;

-- name: VendorItems :many
SELECT i.id, i.kind, i.name, i.description, i.photo_url, i.price_kobo, i.adult_only, i.sort_order,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', x.id, 'name', x.name, 'stock', x.stock) ORDER BY x.sort_order)
              FROM vendor_item_variants x WHERE x.item_id = i.id), '[]')::jsonb AS variants
FROM vendor_items i
WHERE i.vendor_id = $1 AND i.archived_at IS NULL
ORDER BY i.sort_order, i.created_at;

-- name: CountItems :one
SELECT count(*)::integer FROM vendor_items WHERE vendor_id = $1 AND archived_at IS NULL;

-- name: CreateItem :one
INSERT INTO vendor_items (vendor_id, kind, name, description, photo_url, price_kobo, adult_only, sort_order)
VALUES (sqlc.arg('vendor_id'), sqlc.arg('kind'), sqlc.arg('name'), sqlc.arg('description'), sqlc.arg('photo_url'),
    sqlc.arg('price_kobo'), sqlc.arg('adult_only'), sqlc.arg('sort_order'))
RETURNING id;

-- name: UpdateItem :execrows
UPDATE vendor_items SET kind = sqlc.arg('kind'), name = sqlc.arg('name'), description = sqlc.arg('description'),
    photo_url = sqlc.arg('photo_url'), price_kobo = sqlc.arg('price_kobo'), adult_only = sqlc.arg('adult_only'),
    sort_order = sqlc.arg('sort_order'), updated_at = now()
WHERE id = sqlc.arg('id') AND vendor_id = sqlc.arg('vendor_id') AND archived_at IS NULL;

-- name: ReplaceVariants :exec
-- An item's variants, in order. Stock -1 means not counted.
WITH gone AS (DELETE FROM vendor_item_variants WHERE item_id = sqlc.arg('item_id')::uuid)
INSERT INTO vendor_item_variants (item_id, name, stock, sort_order)
SELECT sqlc.arg('item_id')::uuid, (sqlc.arg('names')::text[])[g.i], NULLIF((sqlc.arg('stocks')::integer[])[g.i], -1), g.i
FROM generate_subscripts(sqlc.arg('names')::text[], 1) AS g(i);

-- name: ArchiveItem :execrows
UPDATE vendor_items SET archived_at = now() WHERE id = $1 AND vendor_id = $2 AND archived_at IS NULL;

-- name: SearchVendors :many
-- The directory: by name, category and city. A search puts the closest
-- names first; otherwise the busiest vendors lead.
SELECT v.id, v.name, v.city, v.categories, v.logo_url, v.photos,
    (SELECT count(*) FROM stalls s WHERE s.vendor_id = v.id AND s.status = 'confirmed')::integer AS stalls_count,
    EXISTS (SELECT 1 FROM vendor_shortlists l WHERE l.vendor_id = v.id AND l.organizer_id = sqlc.arg('viewer_id')::uuid) AS shortlisted
FROM vendors v
WHERE (sqlc.arg('q')::text = '' OR v.name ILIKE '%' || sqlc.arg('q')::text || '%' OR similarity(v.name, sqlc.arg('q')::text) > 0.3)
  AND (sqlc.arg('category')::text = '' OR sqlc.arg('category')::text = ANY (v.categories))
  AND (sqlc.arg('city')::text = '' OR v.city ILIKE sqlc.arg('city')::text)
  AND (NOT sqlc.arg('shortlisted_only')::boolean
       OR EXISTS (SELECT 1 FROM vendor_shortlists l WHERE l.vendor_id = v.id AND l.organizer_id = sqlc.arg('viewer_id')::uuid))
ORDER BY (sqlc.arg('q')::text <> '' AND lower(v.name) = lower(sqlc.arg('q')::text)) DESC,
    CASE WHEN sqlc.arg('q')::text = '' THEN 0 ELSE similarity(v.name, sqlc.arg('q')::text) END DESC,
    stalls_count DESC, v.name, v.id
LIMIT sqlc.arg('row_limit') OFFSET sqlc.arg('row_offset');

-- name: AddToShortlist :exec
INSERT INTO vendor_shortlists (organizer_id, vendor_id) VALUES ($1, $2) ON CONFLICT DO NOTHING;

-- name: RemoveFromShortlist :exec
DELETE FROM vendor_shortlists WHERE organizer_id = $1 AND vendor_id = $2;

-- ---- Stall plans ----

-- name: EventForStalls :one
-- An event with when it starts and ends (its scheduled dates).
SELECT e.id, e.organizer_id, e.status, e.name, u.email AS organizer_email,
    COALESCE((SELECT min(d.starts_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled'), e.starts_at)::timestamptz AS first_starts_at,
    COALESCE((SELECT max(d.ends_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled'), e.ends_at)::timestamptz AS last_ends_at
FROM events e JOIN users u ON u.id = e.organizer_id
WHERE e.id = $1;

-- name: GetStallPlan :one
SELECT * FROM stall_plans WHERE event_id = $1;

-- name: UpsertStallPlan :exec
INSERT INTO stall_plans (event_id, accepts_requests, pay_by) VALUES ($1, $2, $3)
ON CONFLICT (event_id) DO UPDATE SET accepts_requests = EXCLUDED.accepts_requests, pay_by = EXCLUDED.pay_by, updated_at = now();

-- name: StallTypes :many
-- An event's stall types, with how many stalls of each are confirmed and
-- how many vendors are still in conversation.
SELECT t.*,
    (SELECT count(*) FROM stalls s WHERE s.stall_type_id = t.id AND s.status = 'confirmed')::integer AS confirmed,
    (SELECT count(*) FROM stalls s WHERE s.stall_type_id = t.id AND s.status IN ('invited', 'requested', 'awaiting_payment'))::integer AS in_progress
FROM stall_types t
WHERE t.event_id = $1 AND t.archived_at IS NULL
ORDER BY t.sort_order, t.name;

-- name: InsertStallType :exec
INSERT INTO stall_types (event_id, name, category, fee_kobo, quantity, includes, sort_order)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: UpdateStallType :execrows
UPDATE stall_types SET name = $3, category = $4, fee_kobo = $5, quantity = $6, includes = $7, sort_order = $8
WHERE id = $1 AND event_id = $2 AND archived_at IS NULL;

-- name: OpenStallsOfType :one
SELECT count(*)::integer FROM stalls
WHERE stall_type_id = $1 AND status IN ('invited', 'requested', 'awaiting_payment', 'confirmed');

-- name: ArchiveStallType :exec
UPDATE stall_types SET archived_at = now() WHERE id = $1 AND event_id = $2;

-- name: GetStallType :one
SELECT * FROM stall_types WHERE id = $1 AND event_id = $2 AND archived_at IS NULL;

-- name: TakeStall :execrows
-- Takes one stall of a type. Over the limit, the type's check fails.
UPDATE stall_types SET taken = taken + 1 WHERE id = $1;

-- name: ReleaseStall :exec
UPDATE stall_types SET taken = greatest(taken - 1, 0) WHERE id = $1;

-- name: EventsOpenToRequests :many
-- Published events still to come whose organiser takes requests, soonest
-- first, for vendors looking for somewhere to sell (never their own).
SELECT e.id, e.name, e.image_url, e.city, p.pay_by,
    COALESCE((SELECT min(d.starts_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()), e.starts_at)::timestamptz AS starts_at
FROM stall_plans p JOIN events e ON e.id = p.event_id
WHERE p.accepts_requests AND p.pay_by > now() AND e.status = 'published' AND e.series_ends_at > now()
  AND e.organizer_id <> sqlc.arg('viewer_id')::uuid
  AND EXISTS (SELECT 1 FROM stall_types t WHERE t.event_id = e.id AND t.archived_at IS NULL AND t.taken < t.quantity)
ORDER BY starts_at, e.id
LIMIT 50;

-- name: OpenEventForVendors :one
-- One event taking requests, as a vendor deciding whether to ask sees it.
SELECT e.id, e.name, e.image_url, e.city, p.pay_by, u.full_name AS host_name,
    COALESCE((SELECT min(d.starts_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled' AND d.ends_at > now()), e.starts_at)::timestamptz AS starts_at
FROM stall_plans p JOIN events e ON e.id = p.event_id JOIN users u ON u.id = e.organizer_id
WHERE e.id = sqlc.arg('id') AND e.organizer_id <> sqlc.arg('viewer_id')::uuid
  AND p.accepts_requests AND p.pay_by > now() AND e.status = 'published' AND e.series_ends_at > now();

-- name: OpenStallAt :one
-- The vendor's stall at an event that's still going, if there is one.
SELECT id FROM stalls
WHERE event_id = $1 AND vendor_id = $2 AND status IN ('invited', 'requested', 'awaiting_payment', 'confirmed');

-- ---- Stalls: a vendor at an event ----

-- name: CreateStall :one
INSERT INTO stalls (event_id, vendor_id, stall_type_id, origin, status, note, pay_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id;

-- name: GetStall :one
-- A stall with what both sides need to see.
SELECT s.*, v.name AS vendor_name, v.owner_id AS vendor_owner_id, v.logo_url AS vendor_logo_url, v.city AS vendor_city,
    v.categories AS vendor_categories,
    e.name AS event_name, e.organizer_id, e.image_url AS event_image_url, e.status AS event_status,
    COALESCE((SELECT min(d.starts_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled'), e.starts_at)::timestamptz AS event_starts_at,
    t.name AS stall_type_name, t.category AS stall_category, t.fee_kobo, t.includes AS stall_includes
FROM stalls s
JOIN vendors v ON v.id = s.vendor_id
JOIN events e ON e.id = s.event_id
JOIN stall_types t ON t.id = s.stall_type_id
WHERE s.id = $1;

-- name: LockStall :one
SELECT * FROM stalls WHERE id = $1 FOR UPDATE;

-- name: MoveStall :one
-- Moves a stall from one of the given stages to another, stamping when.
UPDATE stalls SET status = sqlc.arg('status')::text,
    stall_type_id = COALESCE(sqlc.narg('stall_type_id')::uuid, stall_type_id),
    closed_reason = CASE WHEN sqlc.arg('closed_reason')::text = '' THEN closed_reason ELSE sqlc.arg('closed_reason')::text END,
    responded_at = CASE WHEN sqlc.arg('status')::text IN ('awaiting_payment', 'declined') AND responded_at IS NULL THEN now() ELSE responded_at END,
    confirmed_at = CASE WHEN sqlc.arg('status')::text = 'confirmed' THEN now() ELSE confirmed_at END,
    closed_at = CASE WHEN sqlc.arg('status')::text IN ('declined', 'expired', 'withdrawn', 'removed', 'cancelled') THEN now() ELSE closed_at END
WHERE id = sqlc.arg('id')::uuid AND status = ANY (sqlc.arg('from_statuses')::text[])
RETURNING id, status;

-- name: EventStalls :many
-- Everyone at an event for its organiser, newest first.
SELECT s.id, s.status, s.origin, s.note, s.closed_reason, s.pay_by, s.created_at, s.responded_at, s.confirmed_at, s.closed_at,
    v.id AS vendor_id, v.name AS vendor_name, v.logo_url AS vendor_logo_url, v.city AS vendor_city, v.categories AS vendor_categories,
    t.id AS stall_type_id, t.name AS stall_type_name, t.fee_kobo
FROM stalls s JOIN vendors v ON v.id = s.vendor_id JOIN stall_types t ON t.id = s.stall_type_id
WHERE s.event_id = $1
ORDER BY s.created_at DESC
LIMIT 500;

-- name: VendorStalls :many
-- A vendor's invitations, requests and stalls, newest first.
SELECT s.id, s.status, s.origin, s.note, s.closed_reason, s.pay_by, s.created_at, s.confirmed_at,
    e.id AS event_id, e.name AS event_name, e.image_url AS event_image_url, e.city AS event_city,
    COALESCE((SELECT min(d.starts_at) FROM event_occurrences d WHERE d.event_id = e.id AND d.status = 'scheduled'), e.starts_at)::timestamptz AS event_starts_at,
    t.name AS stall_type_name, t.fee_kobo
FROM stalls s JOIN events e ON e.id = s.event_id JOIN stall_types t ON t.id = s.stall_type_id
WHERE s.vendor_id = $1
ORDER BY s.created_at DESC
LIMIT 200;

-- name: ExpireStalls :many
-- Invitations, requests and unpaid acceptances past their pay-by date close,
-- unless the vendor is on Paystack right now.
WITH closed AS (
    UPDATE stalls SET status = 'expired', closed_at = now()
    WHERE id IN (
        SELECT s.id FROM stalls s
        WHERE s.status IN ('invited', 'requested', 'awaiting_payment') AND s.pay_by < now()
          AND NOT EXISTS (SELECT 1 FROM stall_payments p WHERE p.stall_id = s.id AND p.status = 'pending' AND p.expires_at > now())
        LIMIT 500 FOR UPDATE SKIP LOCKED)
    RETURNING id, event_id, vendor_id, stall_type_id, origin, responded_at
)
SELECT c.id, c.event_id, c.origin, c.responded_at, v.name AS vendor_name, v.owner_id AS vendor_owner_id,
    e.name AS event_name, e.organizer_id, t.name AS stall_type_name
FROM closed c JOIN vendors v ON v.id = c.vendor_id JOIN events e ON e.id = c.event_id JOIN stall_types t ON t.id = c.stall_type_id;

-- name: StallRemindersDue :many
-- Vendors who still have to accept or pay, three days and one day before
-- the pay-by date. A reminder whose moment came before the stall was even
-- opened (a late invitation) is skipped, and so is one already sent.
SELECT s.id, s.event_id, s.status, s.pay_by, v.owner_id AS vendor_owner_id, u.email AS vendor_email,
    e.name AS event_name, t.name AS stall_type_name, t.fee_kobo, r.key::text AS reminder_key
FROM stalls s
JOIN vendors v ON v.id = s.vendor_id
JOIN users u ON u.id = v.owner_id AND u.deleted_at IS NULL
JOIN events e ON e.id = s.event_id AND e.status = 'published'
JOIN stall_types t ON t.id = s.stall_type_id
CROSS JOIN LATERAL (
    SELECT 'stall-reminder:' || s.id || ':' || min(d) AS key
    FROM unnest('{1,3}'::integer[]) AS d
    WHERE s.pay_by - make_interval(days => d) <= now() AND s.created_at < s.pay_by - make_interval(days => d)) r
WHERE s.status IN ('invited', 'awaiting_payment') AND s.pay_by > now() AND s.pay_by < now() + interval '3 days' AND r.key IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM stall_payments p WHERE p.stall_id = s.id AND p.status = 'pending' AND p.expires_at > now())
  AND NOT EXISTS (SELECT 1 FROM notifications n WHERE n.user_id = v.owner_id AND n.dedupe_key = r.key)
ORDER BY s.pay_by
LIMIT 200
FOR UPDATE OF s SKIP LOCKED;

-- name: StallsOfCalledOffEvents :many
-- Open stalls at events that have been called off.
SELECT s.id FROM stalls s JOIN events e ON e.id = s.event_id
WHERE e.status = 'cancelled' AND s.status IN ('invited', 'requested', 'awaiting_payment', 'confirmed')
LIMIT 200;

-- ---- Paying the stall fee ----

-- name: CreateStallPayment :one
INSERT INTO stall_payments (stall_id, event_id, organizer_id, vendor_owner_id, fee_kobo, vera_fee_kobo, amount_kobo,
    payment_reference, expires_at)
VALUES (sqlc.arg('stall_id'), sqlc.arg('event_id'), sqlc.arg('organizer_id'), sqlc.arg('vendor_owner_id'),
    sqlc.arg('fee_kobo'), sqlc.arg('vera_fee_kobo'), sqlc.arg('fee_kobo')::bigint + sqlc.arg('vera_fee_kobo')::bigint,
    sqlc.arg('payment_reference'), sqlc.arg('expires_at'))
RETURNING *;

-- name: SetStallPaymentURL :exec
UPDATE stall_payments SET authorization_url = $2 WHERE id = $1;

-- name: CancelStallPayment :one
UPDATE stall_payments SET status = 'cancelled' WHERE id = $1 AND status = 'pending' RETURNING id;

-- name: LatestStallPayment :one
SELECT * FROM stall_payments WHERE stall_id = $1 ORDER BY created_at DESC LIMIT 1;

-- name: LockStallPaymentByReference :one
SELECT * FROM stall_payments WHERE payment_reference = $1 FOR UPDATE;

-- name: LockPaidStallPayment :one
SELECT * FROM stall_payments WHERE stall_id = $1 AND status = 'paid' FOR UPDATE;

-- name: MarkStallPaid :exec
-- Paid: the fee waits in the organiser's pending balance until the event is
-- over; Vera's fee is Vera's, less what Paystack kept. All in one statement.
WITH paid AS (
    UPDATE stall_payments SET status = 'paid', paid_at = sqlc.arg('paid_at')::timestamptz,
        processor_fee_kobo = sqlc.arg('processor_fee_kobo')::bigint
    WHERE id = sqlc.arg('payment_id')::uuid AND status IN ('pending', 'expired', 'cancelled')
    RETURNING id, event_id, organizer_id, fee_kobo, vera_fee_kobo, processor_fee_kobo, currency
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, to_account, to_user, amount_kobo, currency, kind, event_id, stall_payment_id)
SELECT txn.id, x.from_account, x.to_account, x.to_user, x.amount, p.currency, x.kind, p.event_id, p.id
FROM paid p, txn, LATERAL (VALUES
    ('outside', 'pending', p.organizer_id, p.fee_kobo, 'stall_fee'),
    ('outside', 'vera', NULL::uuid, p.vera_fee_kobo, 'fee'),
    ('vera', 'paystack_fees', NULL::uuid, p.processor_fee_kobo, 'processor_fee')
) AS x(from_account, to_account, to_user, amount, kind)
WHERE x.amount > 0;

-- name: MarkStallPaymentRefundDue :exec
-- Money going back. The amount depends on whose doing it was (see the table).
UPDATE stall_payments SET status = 'refund_due', refund_cause = sqlc.arg('cause')::text,
    processor_fee_kobo = CASE WHEN status = 'paid' THEN processor_fee_kobo ELSE sqlc.arg('processor_fee_kobo')::bigint END,
    refund_kobo = CASE sqlc.arg('cause')::text
        WHEN 'vendor' THEN amount_kobo - (CASE WHEN status = 'paid' THEN processor_fee_kobo ELSE sqlc.arg('processor_fee_kobo')::bigint END)
        ELSE amount_kobo END
WHERE id = sqlc.arg('payment_id')::uuid AND status IN ('paid', 'pending', 'expired', 'cancelled');

-- name: ExpireStallPayments :many
-- Holds nobody paid for in time give their stall back.
UPDATE stall_payments p SET status = 'expired'
FROM stalls s
WHERE p.id IN (SELECT x.id FROM stall_payments x WHERE x.status = 'pending' AND x.expires_at < now() LIMIT 500 FOR UPDATE SKIP LOCKED)
  AND s.id = p.stall_id
RETURNING p.id, s.stall_type_id;

-- name: StallRefundsDue :many
UPDATE stall_payments SET refund_attempts = refund_attempts + 1
WHERE id IN (SELECT x.id FROM stall_payments x WHERE x.status = 'refund_due' AND x.refund_attempts < 8 LIMIT 20 FOR UPDATE SKIP LOCKED)
RETURNING id, payment_reference, refund_kobo, currency;

-- name: StallPaymentRefunded :exec
-- The money went back. For a stall that was paid, the fee leaves the
-- organiser's pending balance and Vera returns its fee:
--   vendor withdrew   Vera keeps back Paystack's fee from its own
--   organiser's doing the organiser covers Paystack's fee
-- A late payment never reached anyone's balance: Vera covers Paystack's fee.
WITH done AS (
    UPDATE stall_payments SET status = 'refunded'
    WHERE id = sqlc.arg('payment_id')::uuid AND status = 'refund_due'
    RETURNING id, event_id, organizer_id, fee_kobo, vera_fee_kobo, processor_fee_kobo, refund_cause, paid_at, currency
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, amount_kobo, currency, kind, event_id, stall_payment_id)
SELECT txn.id, x.from_account, x.from_user, x.to_account, x.amount, d.currency, x.kind, d.event_id, d.id
FROM done d, txn, LATERAL (VALUES
    -- A paid stall: the fee back out of the organiser's pending balance.
    ('pending', d.organizer_id, 'outside', CASE WHEN d.refund_cause <> 'late' THEN d.fee_kobo ELSE 0 END, 'refund'),
    -- Vera's fee back: less Paystack's when the vendor withdrew.
    ('vera', NULL::uuid, 'outside', CASE d.refund_cause WHEN 'vendor' THEN d.vera_fee_kobo - d.processor_fee_kobo
                                                       WHEN 'organizer' THEN d.vera_fee_kobo ELSE 0 END, 'refund'),
    -- The organiser's doing: they cover what Paystack kept.
    ('pending', d.organizer_id, 'vera', CASE WHEN d.refund_cause = 'organizer' THEN d.processor_fee_kobo ELSE 0 END, 'cancellation_cost'),
    -- Paid too late: Paystack's fee was never booked; Vera bears it.
    ('vera', NULL::uuid, 'paystack_fees', CASE WHEN d.refund_cause = 'late' THEN d.processor_fee_kobo ELSE 0 END, 'processor_fee')
) AS x(from_account, from_user, to_account, amount, kind)
WHERE x.amount > 0;

-- name: SettleStallFees :one
-- Stall fees move from the organiser's pending to available balance once
-- the event's last date has been over for the settling delay.
WITH due AS (
    UPDATE stall_payments p SET settled_at = now()
    WHERE p.id IN (
        SELECT x.id FROM stall_payments x
        WHERE x.status = 'paid' AND x.settled_at IS NULL
          AND COALESCE((SELECT max(d.ends_at) FROM event_occurrences d WHERE d.event_id = x.event_id AND d.status = 'scheduled'),
                       (SELECT e.ends_at FROM events e WHERE e.id = x.event_id)) + sqlc.arg('delay')::interval < now()
        LIMIT 500 FOR UPDATE SKIP LOCKED)
    RETURNING p.id, p.event_id, p.organizer_id, p.fee_kobo, p.currency
), moved AS (
    INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, to_user, amount_kobo, currency, kind, event_id, stall_payment_id)
    SELECT gen_random_uuid(), 'pending', d.organizer_id, 'available', d.organizer_id, d.fee_kobo, d.currency, 'settlement', d.event_id, d.id
    FROM due d WHERE d.fee_kobo > 0
    RETURNING amount_kobo
)
SELECT count(*)::integer AS payments, COALESCE(sum(amount_kobo), 0)::bigint AS amount_kobo FROM moved;
