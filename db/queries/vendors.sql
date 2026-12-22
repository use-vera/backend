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
-- An item's variants, in order. One that keeps its name keeps its id, so
-- orders and held stock still point at it. Stock -1 means not counted.
-- Stock_was is what the vendor was looking at (-1: they didn't say): the
-- change they made is applied, so stock sold meanwhile isn't put back.
WITH wanted AS (
    SELECT (sqlc.arg('names')::text[])[g.i] AS name, NULLIF((sqlc.arg('stocks')::integer[])[g.i], -1) AS stock,
        NULLIF((sqlc.arg('stock_was')::integer[])[g.i], -1) AS was, g.i AS sort_order
    FROM generate_subscripts(sqlc.arg('names')::text[], 1) AS g(i)
), gone AS (
    DELETE FROM vendor_item_variants v WHERE v.item_id = sqlc.arg('item_id')::uuid
      AND NOT EXISTS (SELECT 1 FROM wanted w WHERE lower(w.name) = lower(v.name))
), kept AS (
    UPDATE vendor_item_variants v SET name = w.name, sort_order = w.sort_order,
        stock = CASE WHEN w.stock IS NOT NULL AND w.was IS NOT NULL AND v.stock IS NOT NULL
                     THEN greatest(v.stock + w.stock - w.was, 0) ELSE w.stock END
    FROM wanted w WHERE v.item_id = sqlc.arg('item_id')::uuid AND lower(w.name) = lower(v.name)
)
INSERT INTO vendor_item_variants (item_id, name, stock, sort_order)
SELECT sqlc.arg('item_id')::uuid, w.name, w.stock, w.sort_order FROM wanted w
WHERE NOT EXISTS (SELECT 1 FROM vendor_item_variants v WHERE v.item_id = sqlc.arg('item_id')::uuid AND lower(v.name) = lower(w.name));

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
  AND (sqlc.arg('city')::text = '' OR v.place = place_key(sqlc.arg('city')::text))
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


-- ---- Ordering from a stall ----

-- name: StallSelling :one
-- Where a stall stands for selling: its event's current date (the one on
-- now, else the next), whether it's open for it, and whether the viewer
-- holds a ticket to the event and to that date.
SELECT s.id, s.status, s.event_id, s.open_date_id, e.organizer_id, e.status AS event_status, e.name AS event_name,
    v.id AS vendor_id, v.owner_id AS vendor_owner_id, v.name AS vendor_name, v.bio AS vendor_bio, v.logo_url AS vendor_logo_url,
    v.photos AS vendor_photos, v.categories AS vendor_categories, v.instagram AS vendor_instagram, t.name AS stall_type_name,
    -- No date left: '' and the event's own times.
    COALESCE(d.id::text, '')::text AS date_id, COALESCE(d.starts_at, e.starts_at)::timestamptz AS starts_at,
    COALESCE(d.ends_at, e.ends_at)::timestamptz AS ends_at,
    EXISTS (SELECT 1 FROM tickets k WHERE k.event_id = e.id AND k.holder_id = sqlc.arg('viewer_id')::uuid AND k.status IN ('valid', 'used')) AS holds_ticket,
    EXISTS (SELECT 1 FROM tickets k WHERE k.date_id = d.id AND k.holder_id = sqlc.arg('viewer_id')::uuid AND k.status IN ('valid', 'used')) AS holds_date
FROM stalls s
JOIN events e ON e.id = s.event_id
JOIN vendors v ON v.id = s.vendor_id
JOIN stall_types t ON t.id = s.stall_type_id
LEFT JOIN LATERAL (
    SELECT o.id, o.starts_at, o.ends_at FROM event_occurrences o
    WHERE o.event_id = e.id AND o.status = 'scheduled' AND o.ends_at > now()
    ORDER BY o.starts_at LIMIT 1) d ON true
WHERE s.id = sqlc.arg('stall_id')::uuid;

-- name: EventMenu :many
-- An event's confirmed stalls, open ones first, for someone going.
SELECT s.id, v.name AS vendor_name, v.logo_url AS vendor_logo_url, v.categories AS vendor_categories, t.name AS stall_type_name,
    COALESCE(s.open_date_id = d.id, false)::boolean AS is_open,
    m.items::integer AS items, m.names::text[] AS names
FROM stalls s
JOIN vendors v ON v.id = s.vendor_id
JOIN stall_types t ON t.id = s.stall_type_id
LEFT JOIN LATERAL (
    SELECT o.id FROM event_occurrences o WHERE o.event_id = s.event_id AND o.status = 'scheduled' AND o.ends_at > now()
    ORDER BY o.starts_at LIMIT 1) d ON true
CROSS JOIN LATERAL (
    SELECT count(*) AS items, COALESCE((array_agg(i.name ORDER BY i.sort_order, i.created_at))[1:3], '{}') AS names
    FROM vendor_items i LEFT JOIN stall_menu_changes c ON c.stall_id = s.id AND c.item_id = i.id
    WHERE i.vendor_id = v.id AND i.archived_at IS NULL AND COALESCE(c.offered, true)) m
WHERE s.event_id = $1 AND s.status = 'confirmed'
ORDER BY is_open DESC, v.name, s.id
LIMIT 200;

-- name: EventMenuAccess :one
-- Whether the viewer may see an event's stalls: they hold a ticket, or run it.
SELECT e.organizer_id = sqlc.arg('viewer_id')::uuid AS runs_it,
    EXISTS (SELECT 1 FROM tickets k WHERE k.event_id = e.id AND k.holder_id = sqlc.arg('viewer_id')::uuid AND k.status IN ('valid', 'used')) AS holds_ticket
FROM events e WHERE e.id = sqlc.arg('event_id')::uuid AND e.status = 'published';

-- name: StallMenuItems :many
-- A stall's items for its event, with what the vendor changed for it.
SELECT i.id, i.kind, i.name, i.description, i.photo_url, i.price_kobo, i.adult_only, i.sort_order,
    COALESCE(c.offered, true)::boolean AS offered, COALESCE(c.sold_out, false)::boolean AS sold_out,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', x.id, 'name', x.name, 'stock', x.stock) ORDER BY x.sort_order)
              FROM vendor_item_variants x WHERE x.item_id = i.id), '[]')::jsonb AS variants
FROM stalls s
JOIN vendor_items i ON i.vendor_id = s.vendor_id AND i.archived_at IS NULL
LEFT JOIN stall_menu_changes c ON c.stall_id = s.id AND c.item_id = i.id
WHERE s.id = $1
ORDER BY i.sort_order, i.created_at;

-- name: ChangeStallMenu :execrows
-- Only for the stall's own vendor's items.
INSERT INTO stall_menu_changes (stall_id, item_id, offered, sold_out)
SELECT s.id, i.id, sqlc.arg('offered'), sqlc.arg('sold_out')
FROM stalls s JOIN vendor_items i ON i.vendor_id = s.vendor_id AND i.archived_at IS NULL
WHERE s.id = sqlc.arg('stall_id')::uuid AND i.id = sqlc.arg('item_id')::uuid
ON CONFLICT (stall_id, item_id) DO UPDATE SET offered = EXCLUDED.offered, sold_out = EXCLUDED.sold_out;

-- name: SetStallOpen :exec
UPDATE stalls SET open_date_id = sqlc.narg('date_id')::uuid WHERE id = sqlc.arg('id')::uuid;

-- name: OrderingBuyer :one
-- The buyer, whether this same order was already started, and how many
-- they have waiting to be paid.
SELECT u.email,
    COALESCE((SELECT o.id::text FROM stall_orders o WHERE o.buyer_id = u.id AND o.idempotency_key = sqlc.narg('idempotency_key')::text), '')::text AS existing_order_id,
    (SELECT count(*) FROM stall_orders o WHERE o.buyer_id = u.id AND o.status = 'pending' AND o.expires_at > now())::integer AS unpaid
FROM users u WHERE u.id = sqlc.arg('buyer_id')::uuid AND u.deleted_at IS NULL;

-- name: TakeStock :execrows
-- Holds stock for an order. Nothing comes back when there isn't enough.
UPDATE vendor_item_variants SET stock = stock - sqlc.arg('quantity')::integer
WHERE id = sqlc.arg('id')::uuid AND (stock IS NULL OR stock >= sqlc.arg('quantity')::integer);

-- name: OrderStock :many
-- What an order takes from each variant, in a fixed order so two orders
-- can't deadlock.
SELECT variant_id::uuid AS variant_id, sum(quantity)::integer AS quantity
FROM stall_order_items WHERE order_id = $1 AND variant_id IS NOT NULL
GROUP BY variant_id ORDER BY variant_id;

-- name: ReturnStock :exec
UPDATE vendor_item_variants v SET stock = v.stock + x.quantity
FROM (SELECT variant_id, sum(quantity)::integer AS quantity FROM stall_order_items
      WHERE order_id = ANY (sqlc.arg('order_ids')::uuid[]) AND variant_id IS NOT NULL GROUP BY variant_id) x
WHERE v.id = x.variant_id AND v.stock IS NOT NULL;

-- name: CreateStallOrder :one
INSERT INTO stall_orders (stall_id, event_id, date_id, organizer_id, vendor_owner_id, buyer_id, code, note, items_kobo, processing_fee_kobo,
    amount_kobo, payment_reference, idempotency_key, expires_at)
VALUES (sqlc.arg('stall_id'), sqlc.arg('event_id'), sqlc.arg('date_id'), sqlc.arg('organizer_id'), sqlc.arg('vendor_owner_id'), sqlc.arg('buyer_id'),
    sqlc.arg('code'), sqlc.arg('note'), sqlc.arg('items_kobo'), sqlc.arg('processing_fee_kobo'),
    sqlc.arg('items_kobo')::bigint + sqlc.arg('processing_fee_kobo')::bigint, sqlc.arg('payment_reference'), sqlc.narg('idempotency_key'), sqlc.arg('expires_at'))
RETURNING id, amount_kobo, currency;

-- name: AddOrderItem :exec
INSERT INTO stall_order_items (order_id, position, item_id, variant_id, kind, name, variant_name, adult_only, unit_kobo, quantity)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: SetStallOrderURL :exec
UPDATE stall_orders SET authorization_url = $2 WHERE id = $1;

-- name: GetStallOrder :one
SELECT * FROM stall_order_cards WHERE id = $1;

-- name: MyStallOrders :many
-- The caller's orders, newest first; ones they never paid for are left out.
SELECT * FROM stall_order_cards
WHERE buyer_id = sqlc.arg('buyer_id')::uuid AND status NOT IN ('expired', 'cancelled')
  AND (status <> 'pending' OR expires_at > now())
  AND (sqlc.narg('event_id')::uuid IS NULL OR event_id = sqlc.narg('event_id')::uuid)
ORDER BY created_at DESC LIMIT 100;

-- name: StallQueue :many
-- A stall's orders still to hand over, the longest waiting first.
SELECT * FROM stall_order_cards
WHERE stall_id = $1 AND status IN ('paid', 'preparing', 'ready')
ORDER BY paid_at, id LIMIT 300;

-- name: StallOrdersDone :many
SELECT * FROM stall_order_cards
WHERE stall_id = $1 AND status IN ('collected', 'refund_due', 'refunded') AND paid_at IS NOT NULL
ORDER BY paid_at DESC, id LIMIT 100;

-- name: StallTakings :one
-- What a stall has sold on a date: orders not refunded, and their items.
SELECT count(*)::integer AS orders, COALESCE(sum(items_kobo), 0)::bigint AS items_kobo
FROM stall_orders WHERE stall_id = sqlc.arg('stall_id')::uuid AND date_id = sqlc.arg('date_id')::uuid
  AND status IN ('paid', 'preparing', 'ready', 'collected');

-- name: StallOrderByCode :one
SELECT id FROM stall_orders WHERE stall_id = $1 AND code = $2 AND paid_at IS NOT NULL;

-- name: LockStallOrder :one
SELECT * FROM stall_orders WHERE id = $1 FOR UPDATE;

-- name: LockStallOrderByReference :one
SELECT * FROM stall_orders WHERE payment_reference = $1 FOR UPDATE;

-- name: NextOrderNumber :one
UPDATE stalls SET last_order_number = last_order_number + 1 WHERE id = $1 RETURNING last_order_number;

-- name: MoveStallOrder :execrows
UPDATE stall_orders SET status = sqlc.arg('status')::text,
    preparing_at = CASE WHEN sqlc.arg('status')::text = 'preparing' THEN now() ELSE preparing_at END,
    ready_at = CASE WHEN sqlc.arg('status')::text = 'ready' THEN now() ELSE ready_at END,
    collected_at = CASE WHEN sqlc.arg('status')::text = 'collected' THEN now() ELSE collected_at END
WHERE id = sqlc.arg('id')::uuid AND status = ANY (sqlc.arg('from_statuses')::text[]);

-- name: MarkStallOrderPaid :exec
-- Paid: the items' price waits in the vendor's pending balance until the
-- date is over. What the buyer paid for processing is Vera's, and covers
-- what Paystack kept. All in one statement.
WITH paid AS (
    UPDATE stall_orders SET status = sqlc.arg('status')::text, number = sqlc.arg('number')::integer, paid_at = sqlc.arg('paid_at')::timestamptz,
        ready_at = CASE WHEN sqlc.arg('status')::text = 'ready' THEN now() END, processor_fee_kobo = sqlc.arg('processor_fee_kobo')::bigint
    WHERE id = sqlc.arg('id')::uuid AND status IN ('pending', 'expired', 'cancelled')
    RETURNING id, event_id, date_id, vendor_owner_id, items_kobo, processing_fee_kobo, processor_fee_kobo, currency
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, to_account, to_user, amount_kobo, currency, kind, event_id, date_id, stall_order_id)
SELECT txn.id, x.from_account, x.to_account, x.to_user, x.amount, p.currency, x.kind, p.event_id, p.date_id, p.id
FROM paid p, txn, LATERAL (VALUES
    ('outside', 'pending', p.vendor_owner_id, p.items_kobo, 'stall_sale'),
    ('outside', 'vera', NULL::uuid, p.processing_fee_kobo, 'fee'),
    ('vera', 'paystack_fees', NULL::uuid, p.processor_fee_kobo, 'processor_fee')
) AS x(from_account, to_account, to_user, amount, kind)
WHERE x.amount > 0;

-- name: RefundStallOrder :execrows
-- Queues the whole payment to go back to the buyer.
UPDATE stall_orders SET status = 'refund_due', refund_cause = sqlc.arg('cause')::text, refund_reason = sqlc.arg('reason')::text,
    processor_fee_kobo = CASE WHEN sqlc.arg('cause')::text = 'late' THEN sqlc.arg('processor_fee_kobo')::bigint ELSE processor_fee_kobo END
WHERE id = sqlc.arg('id')::uuid AND settled_at IS NULL AND status = ANY (sqlc.arg('from_statuses')::text[]);

-- name: StallOrderRefundsDue :many
UPDATE stall_orders SET refund_attempts = refund_attempts + 1
WHERE id IN (SELECT x.id FROM stall_orders x WHERE x.status = 'refund_due' AND x.refund_attempts < 8 LIMIT 50 FOR UPDATE SKIP LOCKED)
RETURNING id, payment_reference, amount_kobo, currency;

-- name: StallOrderRefunded :exec
-- The money went back. The sale leaves the vendor's pending balance, Vera
-- returns the processing charge, and whoever's doing it was covers what
-- Paystack kept. A late payment never reached anyone's balance.
WITH done AS (
    UPDATE stall_orders SET status = 'refunded', refunded_at = now()
    WHERE id = sqlc.arg('id')::uuid AND status = 'refund_due'
    RETURNING id, event_id, date_id, organizer_id, vendor_owner_id, items_kobo, processing_fee_kobo, processor_fee_kobo, refund_cause, currency
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, amount_kobo, currency, kind, event_id, date_id, stall_order_id)
SELECT txn.id, x.from_account, x.from_user, x.to_account, x.amount, d.currency, x.kind, d.event_id, d.date_id, d.id
FROM done d, txn, LATERAL (VALUES
    ('pending', d.vendor_owner_id, 'outside', CASE WHEN d.refund_cause <> 'late' THEN d.items_kobo ELSE 0 END, 'refund'),
    ('vera', NULL::uuid, 'outside', CASE WHEN d.refund_cause <> 'late' THEN d.processing_fee_kobo ELSE 0 END, 'refund'),
    ('pending', CASE d.refund_cause WHEN 'organizer' THEN d.organizer_id ELSE d.vendor_owner_id END, 'vera',
        CASE WHEN d.refund_cause <> 'late' THEN d.processor_fee_kobo ELSE 0 END, 'cancellation_cost'),
    ('vera', NULL::uuid, 'paystack_fees', CASE WHEN d.refund_cause = 'late' THEN d.processor_fee_kobo ELSE 0 END, 'processor_fee')
) AS x(from_account, from_user, to_account, amount, kind)
WHERE x.amount > 0;

-- name: CancelPendingOrder :execrows
UPDATE stall_orders SET status = 'cancelled' WHERE id = $1 AND status = 'pending';

-- name: ExpireStallOrders :many
UPDATE stall_orders SET status = 'expired'
WHERE id IN (SELECT x.id FROM stall_orders x WHERE x.status = 'pending' AND x.expires_at < now() LIMIT 500 FOR UPDATE SKIP LOCKED)
RETURNING id;

-- name: UnservedOrders :many
-- Paid orders that won't be served: their date or event was called off, or
-- the date ended an hour ago and the stall never got them ready.
SELECT o.id, (e.status = 'cancelled' OR d.status = 'cancelled')::boolean AS called_off
FROM stall_orders o JOIN events e ON e.id = o.event_id JOIN event_occurrences d ON d.id = o.date_id
WHERE o.settled_at IS NULL
  AND ((o.status IN ('paid', 'preparing', 'ready') AND (e.status = 'cancelled' OR d.status = 'cancelled'))
       OR (o.status IN ('paid', 'preparing') AND d.ends_at < now() - interval '1 hour'))
LIMIT 200;

-- name: SettleStallOrders :one
-- Vendors' sales move from pending to available once the date has been over
-- for the settling delay: what was handed over, and what was ready and
-- never picked up.
WITH due AS (
    UPDATE stall_orders o SET settled_at = now()
    WHERE o.id IN (
        SELECT x.id FROM stall_orders x JOIN event_occurrences d ON d.id = x.date_id
        WHERE x.status IN ('ready', 'collected') AND x.settled_at IS NULL AND d.status = 'scheduled'
          AND d.ends_at + sqlc.arg('delay')::interval < now()
        LIMIT 1000 FOR UPDATE OF x SKIP LOCKED)
    RETURNING o.id, o.event_id, o.date_id, o.vendor_owner_id, o.items_kobo, o.currency
), moved AS (
    INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, to_user, amount_kobo, currency, kind, event_id, date_id, stall_order_id)
    SELECT gen_random_uuid(), 'pending', d.vendor_owner_id, 'available', d.vendor_owner_id, d.items_kobo, d.currency, 'settlement', d.event_id, d.date_id, d.id
    FROM due d
    RETURNING amount_kobo
)
SELECT count(*)::integer AS orders, COALESCE(sum(amount_kobo), 0)::bigint AS amount_kobo FROM moved;

-- name: OrderedVariants :many
-- What an order asked for, to place it again with another way to pay.
SELECT item_id, variant_id, quantity FROM stall_order_items WHERE order_id = $1 ORDER BY position;
