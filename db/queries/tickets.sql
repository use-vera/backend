-- name: CheckoutContext :one
-- Everything checkout needs to price and allow a purchase, in one read:
-- the event, the date, the tier and its window, the promo code if one was
-- given (and how often this buyer has used it), the add-ons asked for, and
-- whether this buyer already started this same checkout (same idempotency key).
SELECT e.id AS event_id, e.status AS event_status, e.organizer_id, e.name AS event_name, e.fee_mode, e.platform_fee_bps, e.platform_fee_flat_kobo, e.currency,
    d.id AS date_id, d.starts_at, d.ends_at, d.status AS date_status,
    t.id AS tier_id, t.name AS tier_name, t.price_kobo, t.quantity, t.available_from, t.available_until,
    u.email AS buyer_email, u.full_name AS buyer_name,
    COALESCE((SELECT o.id::text FROM orders o WHERE o.buyer_id = u.id AND o.idempotency_key = sqlc.narg('idempotency_key')::text), '')::text AS existing_order_id,
    p.id AS promo_id, p.discount_type, p.discount_value, p.applies_to, p.max_uses, p.uses AS promo_uses, p.per_user_limit,
    p.ends_at AS promo_ends_at, p.active AS promo_active,
    (SELECT count(*) FROM orders o WHERE o.promo_code_id = p.id AND o.buyer_id = u.id AND o.status IN ('pending', 'paid'))::integer AS promo_uses_by_buyer,
    -- Checkouts this buyer has open for the date, so one account can't hold
    -- half the room.
    (SELECT count(*) FROM orders o WHERE o.buyer_id = u.id AND o.date_id = d.id AND o.status = 'pending' AND o.expires_at > now())::integer AS open_checkouts,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('variantId', v.id, 'addOnId', a.id, 'name', a.name, 'variant', v.name,
            'priceKobo', a.price_kobo, 'maxPerTicket', a.max_per_ticket))
        FROM add_on_variants v JOIN add_ons a ON a.id = v.add_on_id
        WHERE a.event_id = e.id AND a.active AND v.id = ANY(sqlc.arg('variant_ids')::uuid[])), '[]')::jsonb AS add_ons
FROM events e
JOIN event_occurrences d ON d.event_id = e.id AND d.id = sqlc.arg('date_id')::uuid
JOIN ticket_tiers t ON t.event_id = e.id AND t.id = sqlc.arg('tier_id')::uuid
JOIN users u ON u.id = sqlc.arg('buyer_id')::uuid AND u.deleted_at IS NULL
LEFT JOIN promo_codes p ON p.event_id = e.id AND p.code = sqlc.narg('promo_code')::citext
WHERE e.id = sqlc.arg('event_id')::uuid;

-- name: SetPayment :exec
UPDATE orders SET authorization_url = $2, access_code = $3, updated_at = now() WHERE id = $1;

-- name: LockOrderByReference :one
SELECT * FROM orders WHERE payment_reference = $1 FOR UPDATE;

-- name: RecordPaymentEvent :exec
INSERT INTO payment_events (source, event_type, reference, status, amount_kobo, currency, outcome)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: GetOrder :one
-- An order with its add-ons and tickets, for its buyer only.
SELECT o.id, o.status, o.kind, o.upgrade_ticket_id, o.quantity, o.unit_base_kobo, o.unit_fee_kobo, o.unit_discount_kobo,
    o.unit_total_kobo, o.add_ons_kobo, o.total_kobo, o.currency,
    o.payment_reference, o.authorization_url, o.access_code, o.expires_at, o.paid_at, o.created_at,
    o.event_id, o.date_id, o.tier_id, e.name AS event_name, t.name AS tier_name, d.starts_at, d.ends_at,
    -- A resale's ticket was issued to its first buyer; it's found through the listing.
    ARRAY(SELECT k.id::text FROM tickets k
          WHERE (o.kind <> 'resale' AND k.order_id = o.id)
             OR (o.kind = 'resale' AND o.status = 'paid' AND k.id = (SELECT rl.ticket_id FROM resale_listings rl WHERE rl.id = o.listing_id))
          ORDER BY k.created_at, k.code)::text[] AS ticket_ids,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('variantId', a.variant_id, 'addOnId', a.add_on_id, 'name', ad.name,
        'variant', v.name, 'quantity', a.quantity, 'redeemed', a.redeemed,
        'unitPrice', jsonb_build_object('baseKobo', a.unit_base_kobo, 'feeKobo', a.unit_fee_kobo,
            'discountKobo', a.unit_discount_kobo, 'totalKobo', a.unit_total_kobo)) ORDER BY ad.sort_order, v.sort_order)
        FROM order_add_ons a JOIN add_ons ad ON ad.id = a.add_on_id JOIN add_on_variants v ON v.id = a.variant_id
        WHERE a.order_id = o.id), '[]')::jsonb AS add_ons
FROM orders o
JOIN events e ON e.id = o.event_id
JOIN ticket_tiers t ON t.id = o.tier_id
JOIN event_occurrences d ON d.id = o.date_id
WHERE o.id = sqlc.arg('id') AND o.buyer_id = sqlc.arg('buyer_id');

-- name: MyTickets :many
-- The wallet, in one read. Upcoming are tickets whose door is still open;
-- past are the rest, newest first.
SELECT k.id, k.code, k.status, k.attendee_name, k.used_at, k.unit_total_kobo, k.order_id, k.barcode_version,
    k.date_id, d.starts_at, d.ends_at, d.status AS date_status,
    e.id AS event_id, e.name AS event_name, e.image_url, e.address, e.city, e.timezone, e.latitude, e.longitude, e.door_opens_minutes,
    e.status AS event_status, e.cancellation_reason, e.geofence_radius_m, e.organizer_id, o.full_name AS organizer_name,
    v.name AS venue_name, t.name AS tier_name,
    -- What the ticket screens show beside the barcode, in the same read:
    -- its resale listing, a send that hasn't been answered, the order's
    -- extras (on the order's first ticket only, so they're counted once) and
    -- whether a pricier tier is on sale for its date.
    jsonb_build_object(
        'resale', (SELECT jsonb_build_object('listingId', rl.id, 'priceKobo', rl.price_kobo, 'listedAt', rl.created_at,
                       'reserved', rl.reserved_bid_id IS NOT NULL AND rl.reserved_until > now(), 'reservedUntil', rl.reserved_until,
                       'openBids', (SELECT count(*) FROM resale_bids b WHERE b.listing_id = rl.id AND b.status = 'open'),
                       'highestBidKobo', (SELECT max(b.amount_kobo) FROM resale_bids b WHERE b.listing_id = rl.id AND b.status = 'open'))
                   FROM resale_listings rl WHERE rl.ticket_id = k.id AND rl.status = 'listed'),
        'pendingTransfer', (SELECT jsonb_build_object('id', tt.id, 'toName', COALESCE(tu.full_name, tt.to_email::text), 'toHandle', tu.handle,
                                'toEmail', COALESCE(tt.to_email::text, ''), 'createdAt', tt.created_at, 'expiresAt', tt.expires_at)
                            FROM ticket_transfers tt LEFT JOIN users tu ON tu.id = tt.to_user_id
                            WHERE tt.ticket_id = k.id AND tt.status = 'pending'),
        'addOns', CASE WHEN k.id = (SELECT f.id FROM tickets f WHERE f.order_id = k.order_id ORDER BY f.created_at, f.code LIMIT 1)
                  THEN COALESCE((SELECT jsonb_agg(jsonb_build_object('addOnId', a.add_on_id, 'variantId', a.variant_id, 'name', ad.name,
                           'variant', v2.name, 'quantity', a.quantity, 'redeemed', a.redeemed, 'redemption', ad.redemption,
                           'location', ad.location, 'unitTotalKobo', a.unit_total_kobo) ORDER BY ad.sort_order, v2.sort_order)
                       FROM order_add_ons a JOIN add_ons ad ON ad.id = a.add_on_id JOIN add_on_variants v2 ON v2.id = a.variant_id
                       WHERE a.order_id = k.order_id), '[]'::jsonb)
                  ELSE '[]'::jsonb END,
        -- Upgrades are for a date still to come (or under way) of a live event.
        'canUpgrade', k.status = 'valid' AND d.status = 'scheduled' AND d.ends_at > now() AND e.status = 'published' AND EXISTS (
            SELECT 1 FROM ticket_tiers up
            LEFT JOIN tier_sales ts ON ts.tier_id = up.id AND ts.occurrence_id = k.date_id
            WHERE up.event_id = k.event_id AND up.id <> k.tier_id AND NOT up.presale
              AND up.price_kobo > (SELECT cur.price_kobo FROM ticket_tiers cur WHERE cur.id = k.tier_id)
              AND (up.available_from IS NULL OR up.available_from <= now())
              AND (up.available_until IS NULL OR up.available_until > now())
              AND COALESCE(ts.sold, 0) + COALESCE(ts.held, 0) < up.quantity)
    )::jsonb AS extras
FROM tickets k
JOIN event_occurrences d ON d.id = k.date_id
JOIN events e ON e.id = k.event_id
JOIN ticket_tiers t ON t.id = k.tier_id
JOIN users o ON o.id = e.organizer_id
LEFT JOIN venues v ON v.id = e.venue_id
WHERE k.holder_id = sqlc.arg('holder_id') AND k.status IN ('valid', 'used')
  AND CASE WHEN sqlc.arg('upcoming')::boolean THEN d.ends_at > sqlc.arg('door_closes_after')::timestamptz
           ELSE d.ends_at <= sqlc.arg('door_closes_after')::timestamptz END
ORDER BY
    CASE WHEN sqlc.arg('upcoming')::boolean THEN d.starts_at END ASC,
    CASE WHEN NOT sqlc.arg('upcoming')::boolean THEN d.starts_at END DESC,
    k.created_at, k.code
LIMIT 300;

-- name: GetTicket :one
SELECT k.id, k.code, k.status, k.attendee_name, k.used_at, k.unit_total_kobo, k.order_id, k.holder_id, k.barcode_version,
    k.date_id, d.starts_at, d.ends_at, d.status AS date_status,
    e.id AS event_id, e.name AS event_name, e.image_url, e.address, e.city, e.timezone, e.latitude, e.longitude, e.door_opens_minutes,
    e.status AS event_status, e.cancellation_reason, e.geofence_radius_m, e.organizer_id, o.full_name AS organizer_name,
    v.name AS venue_name, t.name AS tier_name,
    -- What the ticket screens show beside the barcode, in the same read:
    -- its resale listing, a send that hasn't been answered, the order's
    -- extras (on the order's first ticket only, so they're counted once) and
    -- whether a pricier tier is on sale for its date.
    jsonb_build_object(
        'resale', (SELECT jsonb_build_object('listingId', rl.id, 'priceKobo', rl.price_kobo, 'listedAt', rl.created_at,
                       'reserved', rl.reserved_bid_id IS NOT NULL AND rl.reserved_until > now(), 'reservedUntil', rl.reserved_until,
                       'openBids', (SELECT count(*) FROM resale_bids b WHERE b.listing_id = rl.id AND b.status = 'open'),
                       'highestBidKobo', (SELECT max(b.amount_kobo) FROM resale_bids b WHERE b.listing_id = rl.id AND b.status = 'open'))
                   FROM resale_listings rl WHERE rl.ticket_id = k.id AND rl.status = 'listed'),
        'pendingTransfer', (SELECT jsonb_build_object('id', tt.id, 'toName', COALESCE(tu.full_name, tt.to_email::text), 'toHandle', tu.handle,
                                'toEmail', COALESCE(tt.to_email::text, ''), 'createdAt', tt.created_at, 'expiresAt', tt.expires_at)
                            FROM ticket_transfers tt LEFT JOIN users tu ON tu.id = tt.to_user_id
                            WHERE tt.ticket_id = k.id AND tt.status = 'pending'),
        'addOns', CASE WHEN k.id = (SELECT f.id FROM tickets f WHERE f.order_id = k.order_id ORDER BY f.created_at, f.code LIMIT 1)
                  THEN COALESCE((SELECT jsonb_agg(jsonb_build_object('addOnId', a.add_on_id, 'variantId', a.variant_id, 'name', ad.name,
                           'variant', v2.name, 'quantity', a.quantity, 'redeemed', a.redeemed, 'redemption', ad.redemption,
                           'location', ad.location, 'unitTotalKobo', a.unit_total_kobo) ORDER BY ad.sort_order, v2.sort_order)
                       FROM order_add_ons a JOIN add_ons ad ON ad.id = a.add_on_id JOIN add_on_variants v2 ON v2.id = a.variant_id
                       WHERE a.order_id = k.order_id), '[]'::jsonb)
                  ELSE '[]'::jsonb END,
        -- Upgrades are for a date still to come (or under way) of a live event.
        'canUpgrade', k.status = 'valid' AND d.status = 'scheduled' AND d.ends_at > now() AND e.status = 'published' AND EXISTS (
            SELECT 1 FROM ticket_tiers up
            LEFT JOIN tier_sales ts ON ts.tier_id = up.id AND ts.occurrence_id = k.date_id
            WHERE up.event_id = k.event_id AND up.id <> k.tier_id AND NOT up.presale
              AND up.price_kobo > (SELECT cur.price_kobo FROM ticket_tiers cur WHERE cur.id = k.tier_id)
              AND (up.available_from IS NULL OR up.available_from <= now())
              AND (up.available_until IS NULL OR up.available_until > now())
              AND COALESCE(ts.sold, 0) + COALESCE(ts.held, 0) < up.quantity)
    )::jsonb AS extras
FROM tickets k
JOIN event_occurrences d ON d.id = k.date_id
JOIN events e ON e.id = k.event_id
JOIN ticket_tiers t ON t.id = k.tier_id
JOIN users o ON o.id = e.organizer_id
LEFT JOIN venues v ON v.id = e.venue_id
WHERE k.id = sqlc.arg('id') AND k.holder_id = sqlc.arg('holder_id');

-- name: Attended :one
-- A date of the event this person held a ticket for that has ended: what
-- lets them rate it. Becomes "was checked in" with the door milestone.
SELECT k.date_id FROM tickets k JOIN event_occurrences d ON d.id = k.date_id
WHERE k.holder_id = sqlc.arg('user_id') AND k.event_id = sqlc.arg('event_id')
  AND k.status IN ('valid', 'used') AND d.ends_at < now()
ORDER BY (k.status = 'used') DESC, d.ends_at DESC
LIMIT 1;

-- name: TicketBlockers :one
-- What stops an account being deleted: tickets for dates still to come,
-- checkouts in progress, money in the wallet and withdrawals on their way.
SELECT
    (SELECT count(*) FROM tickets k JOIN event_occurrences d ON d.id = k.date_id
     WHERE k.holder_id = $1 AND k.status = 'valid' AND d.ends_at > now())::integer AS upcoming_tickets,
    (SELECT count(*) FROM orders o WHERE o.buyer_id = $1 AND o.status = 'pending' AND o.expires_at > now())::integer AS pending_orders,
    (COALESCE((SELECT sum(l.amount_kobo) FROM ledger_entries l WHERE l.to_user = $1 AND l.to_account IN ('pending', 'available')), 0)
   - COALESCE((SELECT sum(l.amount_kobo) FROM ledger_entries l WHERE l.from_user = $1 AND l.from_account IN ('pending', 'available')), 0))::bigint AS wallet_kobo,
    (SELECT count(*) FROM withdrawals w WHERE w.user_id = $1 AND w.status IN ('queued', 'sending'))::integer AS withdrawals_open;


-- name: PlaceOrder :one
-- A whole checkout in one statement. It takes the seats (the row lock makes
-- concurrent checkouts queue, and the WHERE re-checks what's left after
-- each one, so seats can't be oversold), takes add-on stock the same way,
-- uses the promo code, records the order and its add-ons, and for a free
-- order issues one ticket per seat and writes the audit row.
--
-- It always returns one row saying what went short. With add-ons or a code,
-- the caller runs it in a transaction and rolls back if anything did, so a
-- half-taken checkout never stays; a plain checkout can't half-succeed.
WITH reserved AS (
    INSERT INTO tier_sales (occurrence_id, tier_id, sold, held)
    SELECT sqlc.arg('date_id')::uuid, t.id,
        CASE WHEN sqlc.arg('sell')::boolean THEN sqlc.arg('quantity')::integer ELSE 0 END,
        CASE WHEN sqlc.arg('sell')::boolean THEN 0 ELSE sqlc.arg('quantity')::integer END
    FROM ticket_tiers t WHERE t.id = sqlc.arg('tier_id')::uuid AND sqlc.arg('quantity')::integer <= t.quantity
    ON CONFLICT (occurrence_id, tier_id) DO UPDATE SET
        sold = tier_sales.sold + EXCLUDED.sold,
        held = tier_sales.held + EXCLUDED.held
    WHERE tier_sales.sold + tier_sales.held + sqlc.arg('quantity')::integer
        <= (SELECT t.quantity FROM ticket_tiers t WHERE t.id = sqlc.arg('tier_id')::uuid)
    RETURNING 1
), addon_input AS (
    SELECT (j->>'variant_id')::uuid AS variant_id, (j->>'add_on_id')::uuid AS add_on_id, (j->>'quantity')::integer AS quantity,
        (j->>'unit_base_kobo')::bigint AS unit_base_kobo, (j->>'unit_fee_kobo')::bigint AS unit_fee_kobo,
        (j->>'unit_discount_kobo')::bigint AS unit_discount_kobo, (j->>'unit_total_kobo')::bigint AS unit_total_kobo
    FROM jsonb_array_elements(sqlc.arg('add_ons')::jsonb) AS j
), addons_reserved AS (
    INSERT INTO add_on_sales (date_id, variant_id, sold, held)
    SELECT sqlc.arg('date_id')::uuid, ai.variant_id,
        CASE WHEN sqlc.arg('sell')::boolean THEN ai.quantity ELSE 0 END,
        CASE WHEN sqlc.arg('sell')::boolean THEN 0 ELSE ai.quantity END
    FROM addon_input ai JOIN add_on_variants v ON v.id = ai.variant_id WHERE ai.quantity <= v.stock
    ON CONFLICT (date_id, variant_id) DO UPDATE SET
        sold = add_on_sales.sold + EXCLUDED.sold,
        held = add_on_sales.held + EXCLUDED.held
    WHERE add_on_sales.sold + add_on_sales.held + EXCLUDED.sold + EXCLUDED.held
        <= (SELECT v.stock FROM add_on_variants v WHERE v.id = EXCLUDED.variant_id)
    RETURNING variant_id
), promo_used AS (
    UPDATE promo_codes p SET uses = p.uses + 1
    WHERE p.id = sqlc.narg('promo_code_id')::uuid AND p.active AND (p.max_uses = 0 OR p.uses < p.max_uses)
    RETURNING p.id
), created AS (
    INSERT INTO orders (
        buyer_id, event_id, date_id, tier_id, quantity, status, kind, upgrade_ticket_id, unit_base_kobo, unit_fee_kobo,
        unit_discount_kobo, unit_total_kobo, add_ons_kobo, total_kobo, vera_fee_kobo, fee_mode, platform_fee_bps, currency, attendee_name,
        payment_reference, idempotency_key, promo_code_id, expires_at, paid_at)
    SELECT sqlc.arg('buyer_id')::uuid, sqlc.arg('event_id')::uuid, sqlc.arg('date_id')::uuid, sqlc.arg('tier_id')::uuid,
        sqlc.arg('quantity')::smallint, CASE WHEN sqlc.arg('sell')::boolean THEN 'paid' ELSE 'pending' END,
        sqlc.arg('kind')::text, sqlc.narg('upgrade_ticket_id')::uuid,
        sqlc.arg('unit_base_kobo')::bigint, sqlc.arg('unit_fee_kobo')::bigint, sqlc.arg('unit_discount_kobo')::bigint,
        sqlc.arg('unit_total_kobo')::bigint, sqlc.arg('add_ons_kobo')::bigint, sqlc.arg('total_kobo')::bigint, sqlc.arg('vera_fee_kobo')::bigint,
        sqlc.arg('fee_mode')::text, sqlc.arg('platform_fee_bps')::integer, sqlc.arg('currency')::text, sqlc.arg('attendee_name')::text,
        sqlc.narg('payment_reference')::text, sqlc.narg('idempotency_key')::text, sqlc.narg('promo_code_id')::uuid,
        sqlc.arg('expires_at')::timestamptz, CASE WHEN sqlc.arg('sell')::boolean THEN now() END
    WHERE EXISTS (SELECT 1 FROM reserved)
      AND (SELECT count(*) FROM addons_reserved) = (SELECT count(*) FROM addon_input)
      AND (sqlc.narg('promo_code_id')::uuid IS NULL OR EXISTS (SELECT 1 FROM promo_used))
    RETURNING *
), lines AS (
    INSERT INTO order_add_ons (order_id, variant_id, add_on_id, quantity, unit_base_kobo, unit_fee_kobo, unit_discount_kobo, unit_total_kobo)
    SELECT c.id, ai.variant_id, ai.add_on_id, ai.quantity, ai.unit_base_kobo, ai.unit_fee_kobo, ai.unit_discount_kobo, ai.unit_total_kobo
    FROM created c, addon_input ai
), issued AS (
    INSERT INTO tickets (code, order_id, event_id, date_id, tier_id, buyer_id, holder_id, attendee_name,
        unit_base_kobo, unit_fee_kobo, unit_discount_kobo, unit_total_kobo)
    SELECT code, c.id, c.event_id, c.date_id, c.tier_id, c.buyer_id, c.buyer_id, c.attendee_name,
        c.unit_base_kobo, c.unit_fee_kobo, c.unit_discount_kobo, c.unit_total_kobo
    FROM created c, unnest(sqlc.arg('codes')::text[]) AS code
    RETURNING id
), audited AS (
    -- Audited in the same statement, so the seat row's lock is held for one
    -- statement and not across extra round trips.
    INSERT INTO audit_log (actor_id, action, subject_type, subject_id, ip, request_id, metadata)
    SELECT c.buyer_id, 'tickets.issued', 'order', c.id::text, sqlc.narg('ip')::inet, NULLIF(sqlc.arg('request_id')::text, ''),
        jsonb_build_object('quantity', c.quantity, 'totalKobo', c.total_kobo)
    FROM created c WHERE sqlc.arg('sell')::boolean
)
SELECT
    EXISTS (SELECT 1 FROM reserved) AS seats_ok,
    ((SELECT count(*) FROM addons_reserved) = (SELECT count(*) FROM addon_input)) AS add_ons_ok,
    COALESCE(sqlc.narg('promo_code_id')::uuid IS NULL OR EXISTS (SELECT 1 FROM promo_used), false)::boolean AS promo_ok,
    COALESCE((SELECT c.id::text FROM created c), '')::text AS order_id,
    COALESCE((SELECT c.created_at FROM created c), now())::timestamptz AS created_at,
    ARRAY(SELECT i.id::text FROM issued i)::text[] AS ticket_ids;

-- name: CompletePaidOrder :one
-- Money arrived for an order. Seats and extras still held become sold; if
-- the hold ran out, they are taken again, but only if every one of them is
-- still available: the rows are locked and checked first, and then either
-- everything happens or nothing does. The order is paid and one ticket per
-- seat issued, in one statement. A date called off in the meantime gets
-- nothing. No row back means it couldn't be fulfilled: the caller marks the
-- order for a refund.
WITH target AS (
    SELECT o.* FROM orders o JOIN event_occurrences d ON d.id = o.date_id AND d.status = 'scheduled'
    WHERE o.id = sqlc.arg('order_id')::uuid AND o.kind = 'purchase' AND o.status IN ('pending', 'expired', 'cancelled')
), seat_row AS (
    SELECT ts.sold, ts.held, tt.quantity AS capacity FROM tier_sales ts
    JOIN target t ON ts.occurrence_id = t.date_id AND ts.tier_id = t.tier_id
    JOIN ticket_tiers tt ON tt.id = t.tier_id
    FOR UPDATE OF ts
), addon_rows AS (
    SELECT s.sold, s.held, v.stock, a.quantity FROM add_on_sales s
    JOIN target t ON s.date_id = t.date_id
    JOIN order_add_ons a ON a.order_id = t.id AND a.variant_id = s.variant_id
    JOIN add_on_variants v ON v.id = a.variant_id
    FOR UPDATE OF s
), promo_row AS (
    -- An order revived after it expired or was cancelled gave its promo use
    -- back; it must win it again, within the code's limits.
    SELECT p.id, p.uses, p.max_uses, p.per_user_limit FROM promo_codes p
    JOIN target t ON p.id = t.promo_code_id AND t.status <> 'pending'
    FOR UPDATE OF p
), ok AS (
    SELECT CASE WHEN t.status = 'pending' THEN true ELSE
        EXISTS (SELECT 1 FROM seat_row r WHERE r.sold + r.held + t.quantity <= r.capacity)
        AND (SELECT count(*) FROM addon_rows r WHERE r.sold + r.held + r.quantity <= r.stock)
            = (SELECT count(*) FROM order_add_ons a WHERE a.order_id = t.id)
        AND (t.promo_code_id IS NULL OR EXISTS (
            SELECT 1 FROM promo_row r
            WHERE (r.max_uses = 0 OR r.uses < r.max_uses)
              AND (SELECT count(*) FROM orders o2
                   WHERE o2.promo_code_id = r.id AND o2.buyer_id = t.buyer_id AND o2.id <> t.id
                     AND o2.status IN ('pending', 'paid')) < r.per_user_limit))
    END AS go FROM target t
), promo_reused AS (
    UPDATE promo_codes p SET uses = p.uses + 1
    FROM promo_row r WHERE p.id = r.id AND (SELECT go FROM ok)
), seats AS (
    UPDATE tier_sales ts SET
        held = ts.held - CASE WHEN t.status = 'pending' THEN t.quantity ELSE 0 END,
        sold = ts.sold + t.quantity
    FROM target t
    WHERE (SELECT go FROM ok) AND ts.occurrence_id = t.date_id AND ts.tier_id = t.tier_id
    RETURNING 1
), extras AS (
    UPDATE add_on_sales s SET
        held = s.held - CASE WHEN t.status = 'pending' THEN a.quantity ELSE 0 END,
        sold = s.sold + a.quantity
    FROM order_add_ons a, target t
    WHERE (SELECT go FROM ok) AND a.order_id = t.id AND s.date_id = t.date_id AND s.variant_id = a.variant_id
), paid AS (
    UPDATE orders o SET status = 'paid', paid_at = sqlc.arg('paid_at')::timestamptz, updated_at = now()
    FROM target t
    WHERE o.id = t.id AND (SELECT go FROM ok) AND EXISTS (SELECT 1 FROM seats)
    RETURNING o.*
), issued AS (
    INSERT INTO tickets (code, order_id, event_id, date_id, tier_id, buyer_id, holder_id, attendee_name,
        unit_base_kobo, unit_fee_kobo, unit_discount_kobo, unit_total_kobo)
    SELECT code, p.id, p.event_id, p.date_id, p.tier_id, p.buyer_id, p.buyer_id, p.attendee_name,
        p.unit_base_kobo, p.unit_fee_kobo, p.unit_discount_kobo, p.unit_total_kobo
    FROM paid p, unnest(sqlc.arg('codes')::text[]) AS code
    RETURNING id
)
SELECT p.id, (SELECT count(*) FROM issued)::integer AS issued FROM paid p;

-- name: CompleteUpgrade :one
-- Money arrived for an upgrade: the ticket moves to the better tier on the
-- same date. Its new seat becomes sold (taken again, if the hold ran out
-- and one is still free), its old seat goes back on sale, and the ticket
-- takes the new tier's price. All or nothing, in one statement.
WITH target AS (
    SELECT o.* FROM orders o
    JOIN event_occurrences d ON d.id = o.date_id AND d.status = 'scheduled'
    JOIN tickets k ON k.id = o.upgrade_ticket_id AND k.status = 'valid'
    WHERE o.id = sqlc.arg('order_id')::uuid AND o.kind = 'upgrade' AND o.status IN ('pending', 'expired', 'cancelled')
), seat_row AS (
    SELECT ts.sold, ts.held, tt.quantity AS capacity FROM tier_sales ts
    JOIN target t ON ts.occurrence_id = t.date_id AND ts.tier_id = t.tier_id
    JOIN ticket_tiers tt ON tt.id = t.tier_id
    FOR UPDATE OF ts
), ok AS (
    SELECT t.status = 'pending' OR EXISTS (SELECT 1 FROM seat_row r WHERE r.sold + r.held + 1 <= r.capacity) AS go FROM target t
), seat AS (
    UPDATE tier_sales ts SET held = ts.held - CASE WHEN t.status = 'pending' THEN 1 ELSE 0 END, sold = ts.sold + 1
    FROM target t
    WHERE (SELECT go FROM ok) AND ts.occurrence_id = t.date_id AND ts.tier_id = t.tier_id
    RETURNING 1
), paid AS (
    UPDATE orders o SET status = 'paid', paid_at = sqlc.arg('paid_at')::timestamptz, updated_at = now()
    FROM target t
    WHERE o.id = t.id AND (SELECT go FROM ok) AND EXISTS (SELECT 1 FROM seat)
    RETURNING o.*
), freed AS (
    UPDATE tier_sales ts SET sold = greatest(ts.sold - 1, 0)
    FROM paid p, tickets k
    WHERE k.id = p.upgrade_ticket_id AND ts.occurrence_id = k.date_id AND ts.tier_id = k.tier_id
)
UPDATE tickets k SET tier_id = p.tier_id, unit_base_kobo = p.unit_base_kobo, unit_fee_kobo = p.unit_fee_kobo,
    unit_discount_kobo = 0, unit_total_kobo = k.unit_total_kobo + p.total_kobo
FROM paid p WHERE k.id = p.upgrade_ticket_id
RETURNING k.id;

-- name: MarkRefundDue :exec
-- Money came in that can't become tickets: the order is marked for a
-- refund (with what Paystack kept, which Vera bears), and if it was still
-- holding anything, that goes back on sale.
WITH marked AS (
    UPDATE orders o SET status = 'refund_due', processor_fee_kobo = sqlc.arg('processor_fee_kobo')::bigint, updated_at = now()
    WHERE o.id = sqlc.arg('order_id') AND o.status <> 'refund_due'
    RETURNING o.id, (SELECT p.status FROM orders p WHERE p.id = o.id) AS was
)
SELECT release_order_holds(m.id) FROM marked m WHERE m.was = 'pending';

-- name: CancelOrder :one
-- A buyer backing out of a checkout gives everything back at once.
WITH cancelled AS (
    UPDATE orders SET status = 'cancelled', updated_at = now()
    WHERE id = sqlc.arg('id') AND buyer_id = sqlc.arg('buyer_id') AND status = 'pending'
    RETURNING id
)
SELECT count(*)::integer AS cancelled FROM cancelled c, LATERAL (SELECT release_order_holds(c.id)) r;

-- name: ExpireOrders :one
-- Gives back what checkouts that ran out of time were holding. Runs every minute.
WITH expired AS (
    UPDATE orders SET status = 'expired', updated_at = now()
    WHERE id IN (SELECT o.id FROM orders o WHERE o.status = 'pending' AND o.expires_at < now() LIMIT 1000 FOR UPDATE SKIP LOCKED)
    RETURNING id
)
SELECT count(*)::integer FROM expired e, LATERAL (SELECT release_order_holds(e.id)) r;

-- name: UpgradeContext :one
-- A ticket and the tier it would move to, with what was paid for it.
SELECT k.status AS ticket_status, k.tier_id AS current_tier_id, k.unit_total_kobo AS paid_kobo, k.unit_fee_kobo AS paid_fee_kobo,
    EXISTS (SELECT 1 FROM resale_listings rl WHERE rl.ticket_id = k.id AND rl.status = 'listed') AS listed,
    e.id AS event_id, e.status AS event_status, e.name AS event_name, e.fee_mode, e.platform_fee_bps, e.platform_fee_flat_kobo, e.currency,
    d.id AS date_id, d.starts_at, d.ends_at, d.status AS date_status,
    t.id AS new_tier_id, t.name AS new_tier_name, t.price_kobo AS new_price_kobo, t.available_from, t.available_until,
    u.email AS buyer_email
FROM tickets k
JOIN events e ON e.id = k.event_id
JOIN event_occurrences d ON d.id = k.date_id
JOIN ticket_tiers t ON t.event_id = e.id AND t.id = sqlc.arg('tier_id')::uuid
JOIN users u ON u.id = k.holder_id
WHERE k.id = sqlc.arg('ticket_id')::uuid AND k.holder_id = sqlc.arg('holder_id')::uuid;

-- name: EventOwner :one
SELECT organizer_id, status, fee_mode, platform_fee_bps FROM events WHERE id = $1;

-- name: AddOnsForOrganizer :many
-- An event's add-ons with every variant, how many have gone on the busiest
-- date (a floor for stock), and whether anyone has ordered it.
SELECT a.id, a.name, a.description, a.price_kobo, a.redemption, a.location, a.max_per_ticket, a.transfers_on_resale,
    a.active, a.sort_order,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', v.id, 'name', v.name, 'stock', v.stock,
        'taken', COALESCE((SELECT max(s.sold + s.held) FROM add_on_sales s WHERE s.variant_id = v.id), 0),
        'sold', COALESCE((SELECT sum(s.sold) FROM add_on_sales s WHERE s.variant_id = v.id), 0),
        'ordered', EXISTS (SELECT 1 FROM order_add_ons oa WHERE oa.variant_id = v.id)) ORDER BY v.sort_order)
        FROM add_on_variants v WHERE v.add_on_id = a.id), '[]')::jsonb AS variants
FROM add_ons a WHERE a.event_id = $1
ORDER BY a.sort_order, a.created_at;

-- name: SyncAddOns :exec
-- Makes the event's add-ons and their variants exactly the list given. Ids
-- are chosen by the caller (new ones fresh), and the caller has already
-- checked every existing id belongs to this event and that nothing ordered
-- is removed or cut below what's gone.
WITH input AS (
    SELECT (j->>'id')::uuid AS id, j->>'name' AS name, j->>'description' AS description, (j->>'price_kobo')::bigint AS price_kobo,
        j->>'redemption' AS redemption, j->>'location' AS location, (j->>'max_per_ticket')::smallint AS max_per_ticket,
        (j->>'transfers_on_resale')::boolean AS transfers_on_resale, (j->>'active')::boolean AS active, (j->>'sort_order')::integer AS sort_order
    FROM jsonb_array_elements(sqlc.arg('add_ons')::jsonb) AS j
), variant_input AS (
    SELECT (v->>'id')::uuid AS id, (j->>'id')::uuid AS add_on_id, v->>'name' AS name, (v->>'stock')::integer AS stock,
        (v->>'sort_order')::integer AS sort_order
    FROM jsonb_array_elements(sqlc.arg('add_ons')::jsonb) AS j, jsonb_array_elements(j->'variants') AS v
), variants_removed AS (
    DELETE FROM add_on_variants av USING add_ons a
    WHERE av.add_on_id = a.id AND a.event_id = sqlc.arg('event_id')::uuid AND av.id NOT IN (SELECT id FROM variant_input)
), removed AS (
    DELETE FROM add_ons a WHERE a.event_id = sqlc.arg('event_id')::uuid AND a.id NOT IN (SELECT id FROM input)
), upserted AS (
    INSERT INTO add_ons (id, event_id, name, description, price_kobo, redemption, location, max_per_ticket, transfers_on_resale, active, sort_order)
    SELECT i.id, sqlc.arg('event_id')::uuid, i.name, i.description, i.price_kobo, i.redemption, i.location, i.max_per_ticket,
        i.transfers_on_resale, i.active, i.sort_order
    FROM input i
    ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, description = EXCLUDED.description, price_kobo = EXCLUDED.price_kobo,
        redemption = EXCLUDED.redemption, location = EXCLUDED.location, max_per_ticket = EXCLUDED.max_per_ticket,
        transfers_on_resale = EXCLUDED.transfers_on_resale, active = EXCLUDED.active, sort_order = EXCLUDED.sort_order
    WHERE add_ons.event_id = sqlc.arg('event_id')::uuid
)
INSERT INTO add_on_variants (id, add_on_id, name, stock, sort_order)
SELECT vi.id, vi.add_on_id, vi.name, vi.stock, vi.sort_order FROM variant_input vi
ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, stock = EXCLUDED.stock, sort_order = EXCLUDED.sort_order;

-- name: ListPromoCodes :many
SELECT id, name, code::text AS code, discount_type, discount_value, applies_to, max_uses, per_user_limit, uses, ends_at,
    is_public, active, created_at
FROM promo_codes WHERE event_id = $1 ORDER BY created_at DESC;

-- name: CreatePromoCode :one
INSERT INTO promo_codes (event_id, name, code, discount_type, discount_value, applies_to, max_uses, per_user_limit, ends_at, is_public)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id;

-- name: UpdatePromoCode :execrows
-- The code and its discount are fixed once it's been used: people were
-- promised that deal. Everything else can change; max uses can't drop
-- below what's been used.
UPDATE promo_codes SET
    name           = COALESCE(sqlc.narg('name'), name),
    active         = COALESCE(sqlc.narg('active'), active),
    is_public      = COALESCE(sqlc.narg('is_public'), is_public),
    per_user_limit = COALESCE(sqlc.narg('per_user_limit'), per_user_limit),
    max_uses       = COALESCE(sqlc.narg('max_uses'), max_uses),
    ends_at        = CASE WHEN sqlc.arg('set_ends_at')::boolean THEN sqlc.narg('ends_at')::timestamptz ELSE ends_at END
WHERE id = sqlc.arg('id') AND event_id = sqlc.arg('event_id')
  AND (sqlc.narg('max_uses')::integer IS NULL OR sqlc.narg('max_uses')::integer = 0 OR sqlc.narg('max_uses')::integer >= uses);

-- name: DeletePromoCode :execrows
-- Only one nobody has used; a used code is deactivated instead.
DELETE FROM promo_codes p WHERE p.id = $1 AND p.event_id = $2 AND p.uses = 0
  AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.promo_code_id = p.id);

-- name: PromoPreview :one
SELECT p.id, p.discount_type, p.discount_value, p.applies_to, p.max_uses, p.uses, p.per_user_limit, p.ends_at, p.active,
    (SELECT count(*) FROM orders o WHERE o.promo_code_id = p.id AND o.buyer_id = sqlc.arg('buyer_id')::uuid
        AND o.status IN ('pending', 'paid'))::integer AS uses_by_buyer,
    e.fee_mode, e.platform_fee_bps, e.platform_fee_flat_kobo,
    -- -1 when no tier was named (or it isn't this event's).
    COALESCE((SELECT t.price_kobo FROM ticket_tiers t WHERE t.id = sqlc.narg('tier_id')::uuid AND t.event_id = p.event_id), -1)::bigint AS tier_price_kobo
FROM promo_codes p JOIN events e ON e.id = p.event_id
WHERE p.event_id = sqlc.arg('event_id')::uuid AND p.code = sqlc.arg('code')::citext AND e.status = 'published';

-- name: JoinWaitlist :one
-- Joining is only for a date that's sold out (every tier), and only once.
WITH target AS (
    SELECT d.id, d.event_id FROM event_occurrences d JOIN events e ON e.id = d.event_id
    WHERE d.id = sqlc.arg('date_id')::uuid AND d.event_id = sqlc.arg('event_id')::uuid
      AND d.status = 'scheduled' AND d.ends_at > now() AND e.status = 'published'
), left_over AS (
    SELECT COALESCE((SELECT sum(t.quantity) FROM ticket_tiers t, target x WHERE t.event_id = x.event_id), 0)
         - COALESCE((SELECT sum(ts.sold + ts.held) FROM tier_sales ts, target x WHERE ts.occurrence_id = x.id), 0) AS seats
), joined AS (
    INSERT INTO waitlist_entries (date_id, event_id, user_id, quantity)
    SELECT x.id, x.event_id, sqlc.arg('user_id')::uuid, sqlc.arg('quantity')::smallint FROM target x, left_over l WHERE l.seats <= 0
    ON CONFLICT (date_id, user_id) DO UPDATE SET quantity = EXCLUDED.quantity
    RETURNING 1
)
SELECT EXISTS (SELECT 1 FROM target) AS found, (SELECT seats FROM left_over)::integer AS seats_left, EXISTS (SELECT 1 FROM joined) AS joined;

-- name: LeaveWaitlist :exec
DELETE FROM waitlist_entries WHERE date_id = $1 AND user_id = $2;

-- name: WaitlistToNotify :many
-- People to tell that seats came back: on each date with seats free, the
-- earliest waiters until their numbers cover what's free. Marked as told in
-- the same statement, so nobody is told twice.
WITH open_dates AS (
    SELECT d.id AS date_id,
        COALESCE((SELECT sum(t.quantity) FROM ticket_tiers t WHERE t.event_id = d.event_id), 0)
        - COALESCE((SELECT sum(ts.sold + ts.held) FROM tier_sales ts WHERE ts.occurrence_id = d.id), 0) AS available
    FROM event_occurrences d JOIN events e ON e.id = d.event_id
    WHERE d.status = 'scheduled' AND d.ends_at > now() AND e.status = 'published'
      AND EXISTS (SELECT 1 FROM waitlist_entries w WHERE w.date_id = d.id AND w.notified_at IS NULL)
), ranked AS (
    SELECT w.date_id, w.user_id, w.quantity, o.available,
        sum(w.quantity) OVER (PARTITION BY w.date_id ORDER BY w.created_at, w.user_id) AS running
    FROM waitlist_entries w JOIN open_dates o ON o.date_id = w.date_id
    WHERE w.notified_at IS NULL AND o.available > 0
)
UPDATE waitlist_entries w SET notified_at = now()
FROM ranked r, users u, event_occurrences d, events e
WHERE w.date_id = r.date_id AND w.user_id = r.user_id AND r.running - r.quantity < r.available
  AND u.id = w.user_id AND u.deleted_at IS NULL AND d.id = w.date_id AND e.id = d.event_id
RETURNING u.id AS user_id, u.email, u.full_name, e.id AS event_id, e.name AS event_name, d.id AS date_id, d.starts_at, e.timezone;

-- name: WaitlistResaleToNotify :many
-- People waiting on a date to tell that resale tickets for it went up since
-- they last heard (or joined), at most once an hour each. Their own
-- listings, and those of anyone either side has blocked, don't count;
-- nor does anyone who has since got a ticket for the date. Marked as told
-- in the same statement, so nobody hears about a listing twice.
WITH due AS (
    SELECT w.date_id, w.user_id,
        (SELECT count(*) FROM resale_listings l
         WHERE l.date_id = w.date_id AND l.status = 'listed' AND l.seller_id <> w.user_id
           AND l.created_at > COALESCE(w.resale_told_at, w.created_at)
           AND NOT EXISTS (SELECT 1 FROM blocks b WHERE (b.blocker_id = l.seller_id AND b.blocked_id = w.user_id)
                                                     OR (b.blocker_id = w.user_id AND b.blocked_id = l.seller_id))) AS fresh
    FROM waitlist_entries w
    JOIN event_occurrences d ON d.id = w.date_id AND d.status = 'scheduled' AND d.ends_at > now()
    JOIN events e ON e.id = d.event_id AND e.status = 'published' AND e.resale_enabled
    WHERE (w.resale_told_at IS NULL OR w.resale_told_at < now() - interval '1 hour')
      AND EXISTS (SELECT 1 FROM resale_listings l WHERE l.date_id = w.date_id AND l.status = 'listed'
                  AND l.created_at > COALESCE(w.resale_told_at, w.created_at))
      AND NOT EXISTS (SELECT 1 FROM tickets k WHERE k.date_id = w.date_id AND k.holder_id = w.user_id AND k.status = 'valid')
)
UPDATE waitlist_entries w SET resale_told_at = now()
FROM due, users u, event_occurrences d, events e
WHERE w.date_id = due.date_id AND w.user_id = due.user_id AND due.fresh > 0
  AND u.id = w.user_id AND u.deleted_at IS NULL AND d.id = w.date_id AND e.id = d.event_id
RETURNING u.id AS user_id, e.id AS event_id, e.name AS event_name, d.id AS date_id, d.starts_at, e.timezone, due.fresh::integer AS fresh;

-- name: ReceiptsDue :many
-- Paid orders still owed a receipt, marked as sent in the same statement.
UPDATE orders o SET receipt_sent_at = now()
FROM users u, events e, event_occurrences d, ticket_tiers t
WHERE o.id IN (SELECT r.id FROM orders r WHERE r.status = 'paid' AND r.receipt_sent_at IS NULL
               ORDER BY r.paid_at LIMIT 200 FOR UPDATE SKIP LOCKED)
  AND u.id = o.buyer_id AND e.id = o.event_id AND d.id = o.date_id AND t.id = o.tier_id
RETURNING o.id, o.kind, o.quantity, o.unit_total_kobo, o.add_ons_kobo, o.total_kobo, o.currency, o.paid_at, o.payment_reference,
    u.email, u.full_name, (u.deleted_at IS NOT NULL)::boolean AS buyer_deleted, e.name AS event_name, e.address, e.timezone,
    d.starts_at, t.name AS tier_name;

-- name: SendTicket :one
-- Offers a ticket to someone. It stays the sender's until they accept.
-- Only a valid ticket for a date still to come, never to yourself, a
-- deleted account, or across a block. An offer that ran out is cleared
-- first, so the ticket can be offered again.
-- By email: an address with an account is that account; one with none
-- gets an offer waiting on the address (by_email). An address whose
-- account can't be sent to (you, blocked, deleted) isn't found, so an email
-- can't get round a block.
WITH recipient AS (
    SELECT u.id FROM users u
    WHERE u.deleted_at IS NULL
      AND (u.id = sqlc.narg('to_user_id')::uuid OR u.handle = sqlc.narg('to_handle')::citext OR u.email = sqlc.narg('to_email')::citext)
      AND u.id <> sqlc.arg('from_user_id')::uuid
      AND NOT EXISTS (SELECT 1 FROM blocks b WHERE (b.blocker_id = u.id AND b.blocked_id = sqlc.arg('from_user_id')::uuid)
                                              OR (b.blocker_id = sqlc.arg('from_user_id')::uuid AND b.blocked_id = u.id))
), by_email AS (
    SELECT sqlc.narg('to_email')::citext AS email
    WHERE sqlc.narg('to_email')::citext IS NOT NULL
      AND NOT EXISTS (SELECT 1 FROM users u WHERE u.email = sqlc.narg('to_email')::citext)
), ticket AS (
    SELECT k.id, d.ends_at, k.event_id, d.id AS date_id FROM tickets k JOIN event_occurrences d ON d.id = k.date_id AND d.status = 'scheduled'
    WHERE k.id = sqlc.arg('ticket_id')::uuid AND k.holder_id = sqlc.arg('from_user_id')::uuid AND k.status = 'valid' AND d.ends_at > now()
      -- A ticket up for resale has to come off sale before it can be sent.
      AND NOT EXISTS (SELECT 1 FROM resale_listings rl WHERE rl.ticket_id = k.id AND rl.status = 'listed')
), stale AS (
    UPDATE ticket_transfers SET status = 'cancelled', responded_at = now()
    WHERE ticket_id = sqlc.arg('ticket_id')::uuid AND status = 'pending' AND expires_at <= now()
), offered AS (
    INSERT INTO ticket_transfers (ticket_id, from_user_id, to_user_id, to_email, expires_at)
    SELECT t.id, sqlc.arg('from_user_id')::uuid, (SELECT id FROM recipient), (SELECT email FROM by_email),
        least(now() + interval '72 hours', t.ends_at)
    FROM ticket t
    WHERE EXISTS (SELECT 1 FROM recipient) OR EXISTS (SELECT 1 FROM by_email)
    RETURNING id
)
SELECT EXISTS (SELECT 1 FROM ticket) AS ticket_ok,
    (EXISTS (SELECT 1 FROM recipient) OR EXISTS (SELECT 1 FROM by_email))::boolean AS recipient_ok,
    COALESCE((SELECT email::text FROM by_email), '')::text AS invite_email,
    COALESCE((SELECT d.starts_at FROM ticket t JOIN event_occurrences d ON d.id = t.date_id), now())::timestamptz AS starts_at,
    COALESCE((SELECT e.timezone FROM ticket t JOIN events e ON e.id = t.event_id), 'Africa/Lagos')::text AS timezone,
    COALESCE((SELECT id::text FROM offered), '')::text AS transfer_id,
    -- For telling the recipient: who sent it, for what.
    COALESCE((SELECT id::text FROM recipient), '')::text AS recipient_id,
    COALESCE((SELECT event_id::text FROM ticket), '')::text AS event_id,
    COALESCE((SELECT e.name FROM ticket t JOIN events e ON e.id = t.event_id), '')::text AS event_name,
    COALESCE((SELECT f.full_name FROM users f WHERE f.id = sqlc.arg('from_user_id')::uuid), '')::text AS sender_name;

-- name: AcceptTransfer :one
-- Taking an offered ticket. In one statement the ticket changes hands, gets
-- a new code and barcode version (so the sender's copy stops working at the
-- door), and the offer is marked accepted.
WITH moved AS (
    UPDATE tickets k SET holder_id = sqlc.arg('user_id')::uuid, barcode_version = k.barcode_version + 1, code = sqlc.arg('new_code')::text,
        attendee_name = ''
    FROM ticket_transfers tr, event_occurrences d
    WHERE tr.id = sqlc.arg('transfer_id')::uuid AND tr.status = 'pending'
      -- Sent to them, or to the email they signed in with.
      AND (tr.to_user_id = sqlc.arg('user_id')::uuid
           OR (tr.to_user_id IS NULL AND tr.to_email = (SELECT u.email FROM users u WHERE u.id = sqlc.arg('user_id')::uuid)))
      AND k.holder_id <> sqlc.arg('user_id')::uuid
      AND tr.expires_at > now() AND k.id = tr.ticket_id AND k.holder_id = tr.from_user_id AND k.status = 'valid'
      AND d.id = k.date_id AND d.status = 'scheduled' AND d.ends_at > now()
    RETURNING k.id
)
UPDATE ticket_transfers SET status = 'accepted', responded_at = now(), to_user_id = sqlc.arg('user_id')::uuid, to_email = NULL
WHERE id = sqlc.arg('transfer_id')::uuid AND EXISTS (SELECT 1 FROM moved)
RETURNING ticket_id;

-- name: RespondToTransfer :execrows
-- Declining (by the recipient) or cancelling (by the sender) an open offer.
UPDATE ticket_transfers tr SET status = sqlc.arg('status')::text, responded_at = now()
WHERE tr.id = sqlc.arg('transfer_id') AND tr.status = 'pending'
  AND ((sqlc.arg('status')::text = 'declined'
        AND (tr.to_user_id = sqlc.arg('user_id')::uuid
             OR (tr.to_user_id IS NULL AND tr.to_email = (SELECT u.email FROM users u WHERE u.id = sqlc.arg('user_id')::uuid))))
    OR (sqlc.arg('status')::text = 'cancelled' AND tr.from_user_id = sqlc.arg('user_id')::uuid));

-- name: Transfers :many
-- Open offers to and from someone.
SELECT tr.id, tr.ticket_id, tr.created_at, tr.expires_at, (tr.from_user_id <> sqlc.arg('user_id')::uuid)::boolean AS incoming,
    f.full_name AS from_name, f.handle AS from_handle, f.avatar_url AS from_avatar,
    COALESCE(r.full_name, tr.to_email::text)::text AS to_name, r.handle AS to_handle, COALESCE(tr.to_email::text, '')::text AS to_email,
    e.id AS event_id, e.name AS event_name, e.image_url, d.id AS date_id, d.starts_at, d.ends_at, t.name AS tier_name
FROM ticket_transfers tr
JOIN users f ON f.id = tr.from_user_id
LEFT JOIN users r ON r.id = tr.to_user_id
JOIN tickets k ON k.id = tr.ticket_id
JOIN events e ON e.id = k.event_id
JOIN event_occurrences d ON d.id = k.date_id
JOIN ticket_tiers t ON t.id = k.tier_id
WHERE tr.status = 'pending' AND tr.expires_at > now()
  AND (tr.to_user_id = sqlc.arg('user_id')::uuid OR tr.from_user_id = sqlc.arg('user_id')::uuid
       OR (tr.to_user_id IS NULL AND tr.to_email = (SELECT u.email FROM users u WHERE u.id = sqlc.arg('user_id')::uuid)))
ORDER BY tr.created_at DESC
LIMIT 100;

-- name: CancelDates :one
-- Calls off dates (one, or every one still to come when the whole event is
-- cancelled) in one statement: the dates, their tickets, checkouts in
-- progress (whose holds go back), refunds for every paid order, and a
-- message to everyone holding tickets.
WITH target_dates AS (
    UPDATE event_occurrences d SET status = 'cancelled', cancelled_at = now()
    -- Only a date that hasn't ended: one that's over has been paid for and
    -- may already be settled and withdrawn, so refunding it would come out
    -- of money that's gone.
    WHERE d.event_id = sqlc.arg('event_id')::uuid AND d.status = 'scheduled' AND d.ends_at > now()
      AND (d.id = sqlc.narg('date_id')::uuid OR sqlc.narg('date_id')::uuid IS NULL)
    RETURNING d.id
), event_cancelled AS (
    UPDATE events SET status = 'cancelled', cancelled_at = now(), cancellation_reason = sqlc.arg('reason')::text, updated_at = now()
    WHERE id = sqlc.arg('event_id')::uuid AND sqlc.narg('date_id')::uuid IS NULL AND status <> 'cancelled'
), tickets_off AS (
    UPDATE tickets k SET status = 'cancelled' FROM target_dates d WHERE k.date_id = d.id AND k.status = 'valid'
    RETURNING k.id
), checkouts_off AS (
    UPDATE orders o SET status = 'cancelled', updated_at = now() FROM target_dates d
    WHERE o.date_id = d.id AND o.status = 'pending'
    RETURNING o.id
), released AS (
    SELECT release_order_holds(c.id) FROM checkouts_off c
), refunds_owed AS (
    INSERT INTO refunds (order_id, amount_kobo, reason)
    SELECT o.id, o.total_kobo, CASE WHEN sqlc.narg('date_id')::uuid IS NULL THEN 'event_cancelled' ELSE 'date_cancelled' END
    FROM orders o JOIN target_dates d ON d.id = o.date_id
    WHERE o.status = 'paid' AND o.total_kobo > 0
    ON CONFLICT (order_id) DO NOTHING
    RETURNING order_id, amount_kobo
), told AS (
    INSERT INTO event_updates (event_id, date_id, kind, message, author_id)
    SELECT sqlc.arg('event_id')::uuid, sqlc.narg('date_id')::uuid, 'cancelled', sqlc.arg('message')::text, sqlc.arg('author_id')::uuid
    WHERE EXISTS (SELECT 1 FROM target_dates)
)
SELECT (SELECT count(*) FROM target_dates)::integer AS dates, (SELECT count(*) FROM tickets_off)::integer AS tickets,
    (SELECT count(*) FROM refunds_owed)::integer AS refunds, COALESCE((SELECT sum(amount_kobo) FROM refunds_owed), 0)::bigint AS refund_kobo,
    -- Paystack keeps its fee on a refunded payment; the organizer bears it.
    COALESCE((SELECT sum(o.processor_fee_kobo) FROM refunds_owed r JOIN orders o ON o.id = r.order_id), 0)::bigint AS cost_kobo;

-- name: QueueRefundsDue :exec
-- Money that came in but couldn't become tickets goes back too.
INSERT INTO refunds (order_id, amount_kobo, reason)
SELECT o.id, o.total_kobo, 'unfulfillable_payment' FROM orders o
WHERE o.status = 'refund_due' AND o.total_kobo > 0
ON CONFLICT (order_id) DO NOTHING;

-- name: ClaimRefunds :many
-- Refunds ready to send. Claimed for 10 minutes, so two workers never
-- send the same one; a crash mid-send just retries after that.
UPDATE refunds r SET next_attempt_at = now() + interval '10 minutes', attempts = r.attempts + 1
FROM orders o
WHERE r.id IN (SELECT q.id FROM refunds q WHERE q.status = 'queued' AND q.next_attempt_at <= now()
               ORDER BY q.next_attempt_at LIMIT 50 FOR UPDATE SKIP LOCKED)
  AND o.id = r.order_id
RETURNING r.id, r.order_id, r.amount_kobo, r.attempts, o.payment_reference, o.currency, o.buyer_id;

-- name: RefundSubmitted :exec
WITH done AS (
    UPDATE refunds rf SET status = 'submitted', submitted_at = now(), last_error = '' WHERE rf.id = sqlc.arg('refund_id')::uuid
    RETURNING rf.order_id
)
UPDATE orders o SET status = 'refunded', updated_at = now() FROM done WHERE o.id = done.order_id;

-- name: RefundFailed :exec
-- Tries again later, backing off; after 8 tries it waits for a person.
UPDATE refunds SET last_error = sqlc.arg('error')::text,
    status = CASE WHEN attempts >= 8 THEN 'failed' ELSE 'queued' END,
    next_attempt_at = now() + (interval '1 minute' * power(2, least(attempts, 10)))
WHERE id = sqlc.arg('refund_id');

-- name: AddAnnouncement :one
INSERT INTO event_updates (event_id, date_id, kind, message, author_id)
SELECT e.id, sqlc.narg('date_id')::uuid, 'announcement', sqlc.arg('message')::text, sqlc.arg('author_id')::uuid
FROM events e WHERE e.id = sqlc.arg('event_id')::uuid AND e.organizer_id = sqlc.arg('author_id')::uuid
  AND (sqlc.narg('date_id')::uuid IS NULL OR EXISTS (SELECT 1 FROM event_occurrences d WHERE d.id = sqlc.narg('date_id')::uuid AND d.event_id = e.id))
RETURNING id;

-- name: ClaimEventUpdates :many
-- Messages ready to go out. Each waits a couple of minutes so a burst of
-- edits becomes one email.
UPDATE event_updates u SET sent_at = now()
FROM events e
WHERE u.id IN (SELECT q.id FROM event_updates q WHERE q.sent_at IS NULL AND q.created_at < now() - interval '2 minutes'
               ORDER BY q.created_at LIMIT 200 FOR UPDATE SKIP LOCKED)
  AND e.id = u.event_id
RETURNING u.id, u.event_id, u.date_id, u.kind, u.message, u.created_at, e.name AS event_name;

-- name: UpdateRecipients :many
-- Everyone holding a ticket for a date still to come (or the one date
-- named). For a cancellation, the tickets just called off count.
SELECT DISTINCT u.id AS user_id, u.email, u.full_name
FROM tickets k
JOIN users u ON u.id = k.holder_id AND u.deleted_at IS NULL
JOIN event_occurrences d ON d.id = k.date_id
WHERE k.event_id = sqlc.arg('event_id')::uuid
  AND (sqlc.narg('date_id')::uuid IS NULL OR k.date_id = sqlc.narg('date_id')::uuid)
  AND d.ends_at > now() - interval '1 day'
  AND (k.status = 'valid' OR (sqlc.arg('cancelled')::boolean AND k.status = 'cancelled'));

-- name: PostSale :exec
-- Writes a paid order into the wallet: the organizer's share waits as
-- pending until the date is over, Vera takes its fee, and what Paystack
-- kept for processing comes out of Vera's fee. Free orders move no money.
-- A resale pays the seller (their asking price) instead of the organizer.
-- The Paystack call that confirmed it is recorded in the same statement.
WITH recorded AS (
    INSERT INTO payment_events (source, event_type, reference, status, amount_kobo, currency, outcome)
    VALUES (sqlc.arg('source')::text, sqlc.arg('event_type')::text, sqlc.arg('reference')::text, sqlc.arg('status')::text,
        sqlc.narg('amount_kobo')::bigint, sqlc.narg('currency')::text, 'issued')
), o AS (
    UPDATE orders SET processor_fee_kobo = sqlc.arg('processor_fee_kobo')::bigint
    WHERE id = sqlc.arg('order_id')::uuid AND status = 'paid' AND total_kobo > 0
      AND NOT EXISTS (SELECT 1 FROM ledger_entries l WHERE l.order_id = sqlc.arg('order_id')::uuid)
    RETURNING id, kind, listing_id, event_id, date_id, total_kobo, vera_fee_kobo, processor_fee_kobo, currency
), payee AS (
    SELECT COALESCE((SELECT rl.seller_id FROM resale_listings rl WHERE rl.id = o.listing_id), ev.organizer_id) AS user_id
    FROM o JOIN events ev ON ev.id = o.event_id
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, to_user, amount_kobo, currency, kind, event_id, date_id, order_id, listing_id)
SELECT txn.id, x.from_account, NULL, x.to_account, x.to_user, x.amount, o.currency, x.kind, o.event_id, o.date_id, o.id, o.listing_id
FROM o, payee, txn, LATERAL (VALUES
    ('outside', 'pending', payee.user_id, o.total_kobo - o.vera_fee_kobo, CASE WHEN o.kind = 'resale' THEN 'resale' ELSE 'sale' END),
    ('outside', 'vera', NULL::uuid, o.vera_fee_kobo, 'fee'),
    ('vera', 'paystack_fees', NULL::uuid, o.processor_fee_kobo, 'processor_fee')
) AS x(from_account, to_account, to_user, amount, kind)
WHERE x.amount > 0;

-- name: RefundOrderMoney :exec
-- Writes a refund into the wallet when Paystack accepts it. For a paid
-- order the buyer gets everything back: the share of whoever was paid (the
-- organizer, or a reseller; from pending, or from available if it was
-- already settled) and Vera's fee.
-- Paystack keeps its processing fee, so when the organizer called the date
-- off, that cost is charged to them. Money that never became tickets (late
-- or wrong payments) is Vera's to send back and Vera bears the cost.
WITH r AS (
    SELECT o.id, o.event_id, o.date_id, o.total_kobo, o.vera_fee_kobo, o.processor_fee_kobo, o.currency,
        o.settled_at IS NOT NULL AS settled, ev.organizer_id,
        COALESCE((SELECT l.to_user FROM ledger_entries l WHERE l.order_id = o.id AND l.kind IN ('sale', 'resale') LIMIT 1), ev.organizer_id) AS payee,
        EXISTS (SELECT 1 FROM ledger_entries l WHERE l.order_id = o.id AND l.kind IN ('sale', 'resale')) AS sold,
        EXISTS (SELECT 1 FROM ledger_entries l WHERE l.order_id = o.id AND (l.kind = 'refund'
            OR (l.kind = 'processor_fee' AND NOT EXISTS (SELECT 1 FROM ledger_entries s WHERE s.order_id = o.id AND s.kind IN ('sale', 'resale'))))) AS done
    FROM orders o JOIN events ev ON ev.id = o.event_id
    WHERE o.id = sqlc.arg('order_id')::uuid
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, to_user, amount_kobo, currency, kind, event_id, date_id, order_id)
SELECT txn.id, x.from_account, x.from_user, x.to_account, x.to_user, x.amount, r.currency, x.kind, r.event_id, r.date_id, r.id
FROM r, txn, LATERAL (VALUES
    (CASE WHEN r.settled THEN 'available' ELSE 'pending' END, r.payee, 'outside', NULL::uuid,
        CASE WHEN r.sold THEN r.total_kobo - r.vera_fee_kobo ELSE 0 END, 'refund'),
    ('vera', NULL::uuid, 'outside', NULL::uuid, CASE WHEN r.sold THEN r.vera_fee_kobo ELSE 0 END, 'refund'),
    (CASE WHEN r.settled THEN 'available' ELSE 'pending' END, r.organizer_id, 'vera', NULL::uuid,
        CASE WHEN r.sold THEN r.processor_fee_kobo ELSE 0 END, 'cancellation_cost'),
    ('vera', NULL::uuid, 'paystack_fees', NULL::uuid, CASE WHEN r.sold THEN 0 ELSE r.processor_fee_kobo END, 'processor_fee')
) AS x(from_account, from_user, to_account, to_user, amount, kind)
WHERE NOT r.done AND x.amount > 0;

-- name: CancellationPreview :one
-- What calling off dates would refund and cost, before the organizer does it.
SELECT count(o.id)::integer AS orders, COALESCE(sum(o.total_kobo), 0)::bigint AS refund_kobo,
    COALESCE(sum(o.processor_fee_kobo), 0)::bigint AS cost_kobo,
    (SELECT count(*) FROM tickets k JOIN event_occurrences d2 ON d2.id = k.date_id
     WHERE d2.event_id = sqlc.arg('event_id')::uuid AND k.status = 'valid' AND d2.status = 'scheduled'
       AND (d2.id = sqlc.narg('date_id')::uuid OR (sqlc.narg('date_id')::uuid IS NULL AND d2.ends_at > now())))::integer AS tickets
FROM orders o JOIN event_occurrences d ON d.id = o.date_id
WHERE d.event_id = sqlc.arg('event_id')::uuid AND d.status = 'scheduled' AND o.status = 'paid' AND o.total_kobo > 0
  AND (d.id = sqlc.narg('date_id')::uuid OR (sqlc.narg('date_id')::uuid IS NULL AND d.ends_at > now()));

-- ---- resale ----

-- name: ResaleOptions :one
-- A ticket from its holder's side: whether it can be resold, the most it
-- can be listed for, and its listing and bids if it is up.
SELECT k.id AS ticket_id, k.status AS ticket_status, (k.unit_base_kobo - k.unit_discount_kobo)::bigint AS face_kobo,
    e.id AS event_id, e.resale_enabled, e.resale_allow_bids, e.resale_max_markup_pct, e.resale_bid_window_hours,
    e.platform_fee_bps, e.platform_fee_flat_kobo, e.currency,
    d.id AS date_id, d.status AS date_status, d.ends_at,
    EXISTS (SELECT 1 FROM ticket_transfers tr WHERE tr.ticket_id = k.id AND tr.status = 'pending' AND tr.expires_at > now()) AS being_sent,
    l.id AS listing_id, l.price_kobo AS listing_price_kobo, l.reserved_until, l.held_until, l.created_at AS listed_at,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', b.id, 'amountKobo', b.amount_kobo, 'status', b.status, 'createdAt', b.created_at,
                                   'bidder', jsonb_build_object('id', bu.id, 'fullName', bu.full_name, 'handle', bu.handle, 'avatarUrl', bu.avatar_url))
                               ORDER BY b.amount_kobo DESC, b.created_at)
              FROM resale_bids b JOIN users bu ON bu.id = b.bidder_id WHERE b.listing_id = l.id AND b.status IN ('open', 'accepted')), '[]')::jsonb AS bids
FROM tickets k
JOIN events e ON e.id = k.event_id
JOIN event_occurrences d ON d.id = k.date_id
LEFT JOIN resale_listings l ON l.ticket_id = k.id AND l.status = 'listed'
WHERE k.id = sqlc.arg('ticket_id')::uuid AND k.holder_id = sqlc.arg('holder_id')::uuid;

-- name: SoldResale :one
-- The sale of a ticket this person listed, once it isn't theirs any more.
SELECT o.unit_base_kobo AS amount_kobo, o.paid_at, e.id AS event_id, e.name AS event_name, u.full_name AS buyer_name
FROM resale_listings l
JOIN orders o ON o.listing_id = l.id AND o.kind = 'resale' AND o.paid_at IS NOT NULL
JOIN tickets k ON k.id = l.ticket_id AND k.holder_id <> l.seller_id
JOIN events e ON e.id = l.event_id
JOIN users u ON u.id = o.buyer_id
WHERE l.ticket_id = sqlc.arg('ticket_id')::uuid AND l.seller_id = sqlc.arg('seller_id')::uuid AND l.status = 'sold'
ORDER BY o.paid_at DESC
LIMIT 1;

-- name: ListForResale :one
-- Puts a ticket up, or changes its price if it's up and nobody is paying
-- for it or holding an accepted bid. The rules are checked again here, so
-- two requests at once can't get round them.
WITH ticket AS (
    SELECT k.id, k.event_id, k.date_id, k.tier_id FROM tickets k
    JOIN events e ON e.id = k.event_id AND e.resale_enabled AND e.status = 'published'
    JOIN event_occurrences d ON d.id = k.date_id AND d.status = 'scheduled' AND d.ends_at > now()
    WHERE k.id = sqlc.arg('ticket_id')::uuid AND k.holder_id = sqlc.arg('seller_id')::uuid AND k.status = 'valid'
      AND sqlc.arg('price_kobo')::bigint <= (k.unit_base_kobo - k.unit_discount_kobo) * (100 + e.resale_max_markup_pct) / 100
      AND NOT EXISTS (SELECT 1 FROM ticket_transfers tr WHERE tr.ticket_id = k.id AND tr.status = 'pending' AND tr.expires_at > now())
), repriced AS (
    UPDATE resale_listings l SET price_kobo = sqlc.arg('price_kobo')::bigint, updated_at = now()
    FROM ticket t
    WHERE l.ticket_id = t.id AND l.status = 'listed'
      AND (l.held_until IS NULL OR l.held_until < now()) AND (l.reserved_until IS NULL OR l.reserved_until < now())
    RETURNING l.id
), listed AS (
    INSERT INTO resale_listings (ticket_id, seller_id, event_id, date_id, tier_id, price_kobo)
    SELECT t.id, sqlc.arg('seller_id')::uuid, t.event_id, t.date_id, t.tier_id, sqlc.arg('price_kobo')::bigint FROM ticket t
    WHERE NOT EXISTS (SELECT 1 FROM resale_listings l WHERE l.ticket_id = t.id AND l.status = 'listed')
    ON CONFLICT DO NOTHING
    RETURNING id
)
SELECT COALESCE((SELECT id::text FROM repriced), (SELECT id::text FROM listed), '')::text AS listing_id;

-- name: TakeDownListing :one
-- The seller takes their ticket off sale, unless someone is paying for it.
WITH down AS (
    UPDATE resale_listings l SET status = 'cancelled', updated_at = now()
    WHERE l.ticket_id = sqlc.arg('ticket_id')::uuid AND l.seller_id = sqlc.arg('seller_id')::uuid AND l.status = 'listed'
      AND (l.held_until IS NULL OR l.held_until < now())
    RETURNING l.id
), bids AS (
    UPDATE resale_bids b SET status = 'lapsed', updated_at = now() FROM down WHERE b.listing_id = down.id AND b.status IN ('open', 'accepted')
)
SELECT count(*)::integer AS taken_down FROM down;

-- name: ResaleMarket :many
-- Tickets for sale for an event (or one date), cheapest first. Ones being
-- paid for, or set aside for an accepted bid, aren't shown, except to the
-- bidder they're set aside for, who pays from here. The viewer's own live or
-- latest offer on each listing comes with it.
SELECT l.id, l.price_kobo, l.date_id, d.starts_at, d.ends_at, t.name AS tier_name, l.created_at,
    e.platform_fee_bps, e.platform_fee_flat_kobo, e.currency, e.resale_allow_bids,
    COALESCE(l.seller_id = sqlc.narg('viewer_id')::uuid, false)::boolean AS mine,
    l.reserved_until, COALESCE(mb.amount_kobo, 0)::bigint AS my_bid_kobo, COALESCE(mb.status, '')::text AS my_bid_status,
    ((k.unit_base_kobo - k.unit_discount_kobo) * (100 + e.resale_max_markup_pct) / 100)::bigint AS max_price_kobo
FROM resale_listings l
JOIN tickets k ON k.id = l.ticket_id
JOIN events e ON e.id = l.event_id AND e.status = 'published' AND e.resale_enabled
JOIN event_occurrences d ON d.id = l.date_id AND d.status = 'scheduled' AND d.ends_at > now()
JOIN ticket_tiers t ON t.id = l.tier_id
LEFT JOIN LATERAL (
    SELECT b.amount_kobo, b.status FROM resale_bids b
    WHERE b.listing_id = l.id AND b.bidder_id = sqlc.narg('viewer_id')::uuid
    ORDER BY b.created_at DESC LIMIT 1
) mb ON true
WHERE l.event_id = sqlc.arg('event_id')::uuid AND l.status = 'listed'
  AND (sqlc.narg('date_id')::uuid IS NULL OR l.date_id = sqlc.narg('date_id')::uuid)
  AND (l.held_until IS NULL OR l.held_until < now())
  AND (l.reserved_until IS NULL OR l.reserved_until < now() OR mb.status = 'accepted')
ORDER BY l.price_kobo, l.created_at
LIMIT 100;

-- name: PlaceBid :one
-- Makes an offer on a listed ticket: below or above the asking price, up to
-- the most the organizer lets it be resold for. A second bid on the same
-- listing replaces the first while it's still open. Also what the seller is
-- told about it.
WITH listing AS (
    SELECT l.id, l.ticket_id, l.seller_id, l.event_id, e.name AS event_name, ((k.unit_base_kobo - k.unit_discount_kobo) * (100 + e.resale_max_markup_pct) / 100)::bigint AS max_price_kobo
    FROM resale_listings l
    JOIN tickets k ON k.id = l.ticket_id
    JOIN events e ON e.id = l.event_id AND e.resale_enabled AND e.resale_allow_bids
    JOIN event_occurrences d ON d.id = l.date_id AND d.status = 'scheduled' AND d.ends_at > now()
    WHERE l.id = sqlc.arg('listing_id')::uuid AND l.status = 'listed' AND l.seller_id <> sqlc.arg('bidder_id')::uuid
      AND NOT EXISTS (SELECT 1 FROM blocks b WHERE (b.blocker_id = l.seller_id AND b.blocked_id = sqlc.arg('bidder_id')::uuid)
                                              OR (b.blocker_id = sqlc.arg('bidder_id')::uuid AND b.blocked_id = l.seller_id))
), bid AS (
    INSERT INTO resale_bids (listing_id, bidder_id, amount_kobo)
    SELECT l.id, sqlc.arg('bidder_id')::uuid, sqlc.arg('amount_kobo')::bigint FROM listing l
    WHERE sqlc.arg('amount_kobo')::bigint <= l.max_price_kobo
    ON CONFLICT (listing_id, bidder_id) WHERE status IN ('open', 'accepted')
    DO UPDATE SET amount_kobo = excluded.amount_kobo, updated_at = now() WHERE resale_bids.status = 'open'
    RETURNING id
)
SELECT EXISTS (SELECT 1 FROM listing) AS listing_ok, COALESCE((SELECT max_price_kobo FROM listing), 0)::bigint AS max_price_kobo,
    COALESCE((SELECT id::text FROM bid), '')::text AS bid_id,
    COALESCE((SELECT ticket_id::text FROM listing), '')::text AS ticket_id,
    COALESCE((SELECT seller_id::text FROM listing), '')::text AS seller_id,
    COALESCE((SELECT event_id::text FROM listing), '')::text AS event_id,
    COALESCE((SELECT event_name FROM listing), '')::text AS event_name,
    COALESCE((SELECT full_name FROM users WHERE id = sqlc.arg('bidder_id')::uuid), '')::text AS bidder_name;

-- name: WithdrawBid :execrows
UPDATE resale_bids SET status = 'withdrawn', updated_at = now()
WHERE listing_id = sqlc.arg('listing_id')::uuid AND bidder_id = sqlc.arg('bidder_id')::uuid AND status = 'open';

-- name: AcceptBid :one
-- The seller takes a bid: the ticket is set aside for that bidder, at their
-- price, for the event's bid window. Not while another accepted bid is
-- still waiting, or someone is paying.
WITH listing AS (
    SELECT l.id, e.resale_bid_window_hours FROM resale_listings l JOIN events e ON e.id = l.event_id
    WHERE l.id = sqlc.arg('listing_id')::uuid AND l.seller_id = sqlc.arg('seller_id')::uuid AND l.status = 'listed'
      AND (l.held_until IS NULL OR l.held_until < now()) AND (l.reserved_until IS NULL OR l.reserved_until < now())
    FOR UPDATE OF l
), lapsed AS (
    UPDATE resale_bids b SET status = 'lapsed', updated_at = now()
    FROM resale_listings l, listing
    WHERE l.id = listing.id AND b.id = l.reserved_bid_id AND b.status = 'accepted'
), accepted AS (
    UPDATE resale_bids b SET status = 'accepted', updated_at = now()
    FROM listing WHERE b.id = sqlc.arg('bid_id')::uuid AND b.listing_id = listing.id AND b.status = 'open'
    RETURNING b.id, b.bidder_id, b.amount_kobo
), reserved AS (
    UPDATE resale_listings l SET reserved_bid_id = a.id, updated_at = now(),
        reserved_until = now() + make_interval(hours => listing.resale_bid_window_hours)
    FROM accepted a, listing WHERE l.id = listing.id
    RETURNING l.reserved_until
)
SELECT a.bidder_id, a.amount_kobo, r.reserved_until, u.email AS bidder_email, e.id AS event_id, e.name AS event_name
FROM accepted a, reserved r, users u, resale_listings l JOIN events e ON e.id = l.event_id
WHERE u.id = a.bidder_id AND l.id = sqlc.arg('listing_id')::uuid;

-- name: RejectBid :execrows
UPDATE resale_bids b SET status = 'rejected', updated_at = now()
FROM resale_listings l
WHERE b.id = sqlc.arg('bid_id')::uuid AND b.listing_id = l.id AND l.id = sqlc.arg('listing_id')::uuid
  AND l.seller_id = sqlc.arg('seller_id')::uuid AND b.status = 'open';

-- name: ResaleCheckoutContext :one
-- Everything needed to sell a listed ticket to a buyer: the listing, its
-- price for this buyer (their accepted bid's, if any), and the fees.
SELECT l.id AS listing_id, l.status AS listing_status, l.seller_id, l.price_kobo, l.held_until, l.reserved_until,
    rb.bidder_id AS reserved_for, rb.amount_kobo AS reserved_amount_kobo,
    e.id AS event_id, e.name AS event_name, e.status AS event_status, e.resale_enabled,
    e.platform_fee_bps, e.platform_fee_flat_kobo, e.currency,
    d.id AS date_id, d.status AS date_status, d.starts_at, d.ends_at,
    t.id AS tier_id, t.name AS tier_name,
    u.email AS buyer_email,
    COALESCE((SELECT o.id::text FROM orders o WHERE o.buyer_id = u.id AND o.idempotency_key = sqlc.narg('idempotency_key')::text), '')::text AS existing_order_id
FROM resale_listings l
JOIN events e ON e.id = l.event_id
JOIN event_occurrences d ON d.id = l.date_id
JOIN ticket_tiers t ON t.id = l.tier_id
JOIN users u ON u.id = sqlc.arg('buyer_id')::uuid AND u.deleted_at IS NULL
LEFT JOIN resale_bids rb ON rb.id = l.reserved_bid_id AND l.reserved_until > now()
WHERE l.id = sqlc.arg('listing_id')::uuid;

-- name: PlaceResaleOrder :one
-- Starts paying for a listed ticket: the listing is held for this checkout
-- (so two buyers can't pay for one ticket) and the order made, together.
WITH held AS (
    UPDATE resale_listings l SET held_by_order = sqlc.arg('order_id')::uuid, held_until = sqlc.arg('expires_at')::timestamptz, updated_at = now()
    WHERE l.id = sqlc.arg('listing_id')::uuid AND l.status = 'listed' AND l.seller_id <> sqlc.arg('buyer_id')::uuid
      AND (l.held_until IS NULL OR l.held_until < now())
      AND (l.reserved_until IS NULL OR l.reserved_until < now()
           OR EXISTS (SELECT 1 FROM resale_bids b WHERE b.id = l.reserved_bid_id AND b.bidder_id = sqlc.arg('buyer_id')::uuid))
    RETURNING l.id, l.event_id, l.date_id, l.tier_id
)
INSERT INTO orders (id, buyer_id, event_id, date_id, tier_id, quantity, status, kind, listing_id, unit_base_kobo, unit_fee_kobo,
    unit_total_kobo, total_kobo, vera_fee_kobo, fee_mode, platform_fee_bps, currency, payment_reference, idempotency_key, expires_at)
SELECT sqlc.arg('order_id')::uuid, sqlc.arg('buyer_id')::uuid, h.event_id, h.date_id, h.tier_id, 1, 'pending', 'resale', h.id,
    sqlc.arg('price_kobo')::bigint, sqlc.arg('fee_kobo')::bigint, sqlc.arg('price_kobo')::bigint + sqlc.arg('fee_kobo')::bigint,
    sqlc.arg('price_kobo')::bigint + sqlc.arg('fee_kobo')::bigint, sqlc.arg('fee_kobo')::bigint, 'passed_on',
    sqlc.arg('platform_fee_bps')::integer, sqlc.arg('currency')::text, sqlc.arg('payment_reference')::text,
    sqlc.narg('idempotency_key')::text, sqlc.arg('expires_at')::timestamptz
FROM held h
RETURNING id, created_at;

-- name: CompleteResale :one
-- Money arrived for a resale: the ticket moves to the buyer with a new code
-- and barcode (the seller's copy stops working), the listing is sold, bids
-- close, and any offer to send the ticket is withdrawn. Only if the ticket
-- is still the seller's and unused, and the listing still theirs to sell to
-- this buyer; all or nothing.
WITH target AS (
    SELECT o.* FROM orders o JOIN event_occurrences d ON d.id = o.date_id AND d.status = 'scheduled'
    WHERE o.id = sqlc.arg('order_id')::uuid AND o.kind = 'resale' AND o.status IN ('pending', 'expired', 'cancelled')
), listing AS (
    SELECT l.id, l.ticket_id, l.seller_id, l.reserved_bid_id FROM resale_listings l JOIN target t ON l.id = t.listing_id
    WHERE l.status = 'listed'
      AND (l.held_by_order = t.id OR l.held_until IS NULL OR l.held_until < now())
      AND (l.reserved_until IS NULL OR l.reserved_until < now()
           OR EXISTS (SELECT 1 FROM resale_bids b WHERE b.id = l.reserved_bid_id AND b.bidder_id = t.buyer_id))
    FOR UPDATE OF l
), ticket AS (
    SELECT k.id FROM tickets k JOIN listing l ON k.id = l.ticket_id
    WHERE k.status = 'valid' AND k.holder_id = l.seller_id
    FOR UPDATE OF k
), sold AS (
    UPDATE resale_listings l SET status = 'sold', sold_at = now(), held_by_order = NULL, held_until = NULL, updated_at = now()
    FROM listing, ticket WHERE l.id = listing.id
    RETURNING l.id, l.ticket_id, l.reserved_bid_id
), moved AS (
    UPDATE tickets k SET holder_id = t.buyer_id, code = sqlc.arg('code')::text, barcode_version = k.barcode_version + 1, attendee_name = ''
    FROM sold s, target t WHERE k.id = s.ticket_id
    RETURNING k.id
), bids AS (
    UPDATE resale_bids b SET status = CASE WHEN b.id = s.reserved_bid_id AND b.bidder_id = t.buyer_id THEN 'paid' ELSE 'lapsed' END,
        updated_at = now()
    FROM sold s, target t WHERE b.listing_id = s.id AND b.status IN ('open', 'accepted')
), offers AS (
    UPDATE ticket_transfers tr SET status = 'cancelled', responded_at = now()
    FROM sold s WHERE tr.ticket_id = s.ticket_id AND tr.status = 'pending'
), paid AS (
    UPDATE orders o SET status = 'paid', paid_at = sqlc.arg('paid_at')::timestamptz, updated_at = now()
    FROM target t WHERE o.id = t.id AND EXISTS (SELECT 1 FROM moved)
    RETURNING o.id
)
SELECT p.id, (SELECT m.id::text FROM moved m)::text AS ticket_id, l.seller_id, t.unit_base_kobo AS price_kobo,
    e.id AS event_id, e.name AS event_name, u.full_name AS buyer_name
FROM paid p, target t, listing l, events e, users u
WHERE e.id = t.event_id AND u.id = t.buyer_id;

-- name: LapseResaleReservations :exec
-- Accepted bids nobody paid for in time lapse; the ticket is back on sale.
WITH due AS (
    UPDATE resale_listings l SET reserved_bid_id = NULL, reserved_until = NULL, updated_at = now()
    WHERE l.status = 'listed' AND l.reserved_until < now()
    RETURNING l.id
)
UPDATE resale_bids b SET status = 'lapsed', updated_at = now()
FROM due WHERE b.listing_id = due.id AND b.status = 'accepted';

-- ---- the organizer's numbers ----

-- name: EventSales :many
-- An event's sales, newest first: who bought what, what it came to and the
-- organizer's share. Resales are listed (the seller, not the organizer,
-- was paid for those).
SELECT o.id, o.kind, o.status, o.quantity, o.total_kobo, o.vera_fee_kobo, o.add_ons_kobo, o.unit_discount_kobo,
    COALESCE(o.paid_at, o.created_at)::timestamptz AS sold_at, o.date_id, d.starts_at, t.name AS tier_name,
    u.full_name AS buyer_name, u.handle AS buyer_handle, COALESCE(p.code::text, '')::text AS promo_code
FROM orders o
JOIN users u ON u.id = o.buyer_id
JOIN event_occurrences d ON d.id = o.date_id
JOIN ticket_tiers t ON t.id = o.tier_id
LEFT JOIN promo_codes p ON p.id = o.promo_code_id
WHERE o.event_id = sqlc.arg('event_id')::uuid AND o.status IN ('paid', 'refunded', 'refund_due')
  AND (sqlc.narg('date_id')::uuid IS NULL OR o.date_id = sqlc.narg('date_id')::uuid)
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (COALESCE(o.paid_at, o.created_at), o.id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY COALESCE(o.paid_at, o.created_at) DESC, o.id DESC
LIMIT sqlc.arg('max')::integer;

-- name: EventInsights :one
-- An event's numbers in one read: tickets, money, check-ins, resale, and
-- breakdowns by tier, by date and by day of sale (in Lagos time).
WITH o AS (
    SELECT * FROM orders WHERE event_id = sqlc.arg('event_id')::uuid AND status IN ('paid', 'refunded')
      AND (sqlc.narg('date_id')::uuid IS NULL OR date_id = sqlc.narg('date_id')::uuid)
), k AS (
    SELECT * FROM tickets WHERE event_id = sqlc.arg('event_id')::uuid AND status IN ('valid', 'used')
      AND (sqlc.narg('date_id')::uuid IS NULL OR date_id = sqlc.narg('date_id')::uuid)
)
SELECT
    (SELECT count(*) FROM k)::integer AS tickets_sold,
    (SELECT count(*) FROM k WHERE status = 'used')::integer AS checked_in,
    (SELECT count(DISTINCT buyer_id) FROM o WHERE kind <> 'resale' AND status = 'paid')::integer AS buyers,
    (SELECT COALESCE(sum(total_kobo), 0) FROM o WHERE kind <> 'resale' AND status = 'paid')::bigint AS gross_kobo,
    (SELECT COALESCE(sum(total_kobo - vera_fee_kobo), 0) FROM o WHERE kind <> 'resale' AND status = 'paid')::bigint AS earnings_kobo,
    (SELECT COALESCE(sum(add_ons_kobo), 0) FROM o WHERE kind <> 'resale' AND status = 'paid')::bigint AS add_ons_kobo,
    (SELECT COALESCE(sum(unit_discount_kobo * quantity), 0) FROM o WHERE kind <> 'resale' AND status = 'paid')::bigint AS discounts_kobo,
    (SELECT COALESCE(sum(total_kobo), 0) FROM o WHERE kind <> 'resale' AND status = 'refunded')::bigint AS refunded_kobo,
    (SELECT count(*) FROM o WHERE kind = 'resale' AND status = 'paid')::integer AS resales,
    (SELECT COALESCE(sum(unit_base_kobo), 0) FROM o WHERE kind = 'resale' AND status = 'paid')::bigint AS resale_kobo,
    (SELECT saved_count FROM events WHERE id = sqlc.arg('event_id')::uuid)::integer AS saves,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('tierId', t.id, 'name', t.name, 'priceKobo', t.price_kobo,
            'capacity', t.quantity * (SELECT count(*) FROM event_occurrences d WHERE d.event_id = t.event_id AND d.status = 'scheduled'
                                      AND (sqlc.narg('date_id')::uuid IS NULL OR d.id = sqlc.narg('date_id')::uuid)),
            'sold', (SELECT count(*) FROM k WHERE k.tier_id = t.id),
            'earningsKobo', (SELECT COALESCE(sum(o.total_kobo - o.vera_fee_kobo), 0) FROM o
                             WHERE o.tier_id = t.id AND o.kind <> 'resale' AND o.status = 'paid')) ORDER BY t.sort_order)
        FROM ticket_tiers t WHERE t.event_id = sqlc.arg('event_id')::uuid), '[]')::jsonb AS tiers,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('dateId', d.id, 'startsAt', d.starts_at, 'status', d.status,
            'sold', (SELECT count(*) FROM k WHERE k.date_id = d.id),
            'checkedIn', (SELECT count(*) FROM k WHERE k.date_id = d.id AND k.status = 'used')) ORDER BY d.starts_at)
        FROM event_occurrences d WHERE d.event_id = sqlc.arg('event_id')::uuid
          AND (sqlc.narg('date_id')::uuid IS NULL OR d.id = sqlc.narg('date_id')::uuid)
          AND EXISTS (SELECT 1 FROM k WHERE k.date_id = d.id)), '[]')::jsonb AS dates,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('day', day, 'tickets', tickets, 'earningsKobo', earnings) ORDER BY day)
        FROM (SELECT (o.paid_at AT TIME ZONE 'Africa/Lagos')::date AS day, sum(o.quantity) AS tickets,
                     sum(o.total_kobo - o.vera_fee_kobo) AS earnings
              FROM o WHERE o.kind = 'purchase' AND o.status = 'paid' AND o.paid_at > now() - interval '90 days'
              GROUP BY 1) days), '[]')::jsonb AS by_day;

-- name: EventAttendees :many
-- Everyone holding a ticket, for the organizer's export.
SELECT k.code, k.attendee_name, u.full_name AS holder_name, u.handle AS holder_handle, t.name AS tier_name,
    d.starts_at, k.status, k.used_at
FROM tickets k
JOIN users u ON u.id = k.holder_id
JOIN ticket_tiers t ON t.id = k.tier_id
JOIN event_occurrences d ON d.id = k.date_id
WHERE k.event_id = sqlc.arg('event_id')::uuid AND k.status IN ('valid', 'used')
  AND (sqlc.narg('date_id')::uuid IS NULL OR k.date_id = sqlc.narg('date_id')::uuid)
ORDER BY d.starts_at, t.sort_order, u.full_name, k.code
LIMIT 50000;

-- name: MyOrders :many
-- The buyer's payments, newest first, for their payment history. Pending
-- ones that never went anywhere are left out once they expire.
SELECT o.id, o.status, o.kind, o.quantity, o.total_kobo, o.currency, o.payment_reference, o.paid_at, o.created_at,
    o.event_id, o.date_id, e.name AS event_name, e.image_url AS event_image_url, t.name AS tier_name, d.starts_at
FROM orders o
JOIN events e ON e.id = o.event_id
JOIN ticket_tiers t ON t.id = o.tier_id
JOIN event_occurrences d ON d.id = o.date_id
WHERE o.buyer_id = sqlc.arg('buyer_id')
  AND NOT (o.status = 'expired' AND o.payment_reference IS NULL)
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (o.created_at, o.id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY o.created_at DESC, o.id DESC
LIMIT sqlc.arg('row_limit');

-- name: ResendReceipt :one
-- Puts a paid order back in the receipt queue, at most once every few
-- minutes. Returns when it was last sent, so a too-soon ask can say so.
WITH target AS (
    SELECT r.id, r.status, r.receipt_sent_at FROM orders r WHERE r.id = sqlc.arg('order_id')::uuid AND r.buyer_id = sqlc.arg('buyer_id')::uuid
), queued AS (
    UPDATE orders o SET receipt_sent_at = NULL
    FROM target
    WHERE o.id = target.id AND target.status = 'paid'
      AND target.receipt_sent_at IS NOT NULL AND target.receipt_sent_at < now() - interval '5 minutes'
    RETURNING o.id
)
SELECT target.status, target.receipt_sent_at, EXISTS (SELECT 1 FROM queued) AS queued FROM target;

-- name: RedeemAddOn :one
-- Hands over extras at a desk (or the door), by the organizer or door
-- staff: one variant of one order, up to what's still to collect. Only for
-- a paid order whose ticket isn't cancelled, on a date that's on.
UPDATE order_add_ons oa SET redeemed = LEAST(oa.quantity, oa.redeemed + sqlc.arg('quantity')::smallint),
    last_redeemed_at = now(), last_redeemed_by = sqlc.arg('staff_id')::uuid
FROM orders o, events e, event_occurrences d, add_ons a, add_on_variants v
WHERE oa.order_id = sqlc.arg('order_id')::uuid AND oa.variant_id = sqlc.arg('variant_id')::uuid
  AND oa.redeemed < oa.quantity
  AND o.id = oa.order_id AND o.status = 'paid' AND o.event_id = sqlc.arg('event_id')::uuid
  AND d.id = o.date_id AND d.status = 'scheduled'
  AND e.id = o.event_id
  AND (e.organizer_id = sqlc.arg('staff_id')::uuid
       OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('staff_id')::uuid))
  AND a.id = oa.add_on_id AND v.id = oa.variant_id
RETURNING oa.order_id, oa.variant_id, oa.add_on_id, a.name, v.name AS variant, a.redemption, a.location, oa.quantity, oa.redeemed;

-- name: ExplainRedeem :one
-- Why a hand-over didn't happen. Only run when it didn't.
SELECT oa.quantity, oa.redeemed, o.status AS order_status, d.status AS date_status,
    (e.organizer_id = sqlc.arg('staff_id')::uuid
     OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('staff_id')::uuid)) AS allowed
FROM order_add_ons oa
JOIN orders o ON o.id = oa.order_id AND o.event_id = sqlc.arg('event_id')::uuid
JOIN events e ON e.id = o.event_id
JOIN event_occurrences d ON d.id = o.date_id
WHERE oa.order_id = sqlc.arg('order_id')::uuid AND oa.variant_id = sqlc.arg('variant_id')::uuid;

-- name: MyWaitlists :many
-- The dates someone is waiting on, soonest first, with their place in line
-- (null once they've been told seats came back).
SELECT w.date_id, w.event_id, e.name AS event_name, d.starts_at, w.quantity, w.created_at, w.notified_at,
    -- 0 once told; the service shows that as no place in line.
    CASE WHEN w.notified_at IS NULL THEN (
        SELECT count(*) FROM waitlist_entries o
        WHERE o.date_id = w.date_id AND o.notified_at IS NULL AND (o.created_at, o.user_id) <= (w.created_at, w.user_id))
    ELSE 0 END::integer AS position
FROM waitlist_entries w
JOIN event_occurrences d ON d.id = w.date_id AND d.status = 'scheduled' AND d.ends_at > now()
JOIN events e ON e.id = w.event_id AND e.status = 'published'
WHERE w.user_id = $1
ORDER BY d.starts_at, w.date_id
LIMIT 100;

-- name: DeskAccess :one
-- Whether someone may work an event's door or desk: its organizer or staff.
SELECT (e.organizer_id = sqlc.arg('user_id')::uuid
        OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('user_id')::uuid))::boolean AS allowed
FROM events e WHERE e.id = sqlc.arg('event_id')::uuid;

-- name: AddOnFulfilment :many
-- Each extra's standing for an event (or one date): how many were bought on
-- paid orders and how many have been handed over.
SELECT a.id AS add_on_id, v.id AS variant_id, a.name, v.name AS variant, a.redemption,
    sum(oa.quantity)::integer AS sold, sum(oa.redeemed)::integer AS collected
FROM order_add_ons oa
JOIN orders o ON o.id = oa.order_id AND o.status = 'paid' AND o.event_id = sqlc.arg('event_id')::uuid
JOIN add_ons a ON a.id = oa.add_on_id
JOIN add_on_variants v ON v.id = oa.variant_id
WHERE sqlc.narg('date_id')::uuid IS NULL OR o.date_id = sqlc.narg('date_id')::uuid
GROUP BY a.id, v.id, a.name, v.name, a.redemption
ORDER BY a.name, v.name;

-- name: DeskLookup :one
-- A ticket by its typed code, for the extras desk: who holds it and what its
-- order bought, without checking it in.
SELECT k.id, k.code, k.status, k.order_id, k.date_id, d.starts_at, d.status AS date_status, k.used_at, t.name AS tier_name,
    COALESCE(NULLIF(k.attendee_name, ''), h.full_name)::text AS name, h.avatar_url,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('orderId', oa.order_id, 'variantId', oa.variant_id, 'addOnId', oa.add_on_id,
        'name', a.name, 'variant', v.name, 'redemption', a.redemption, 'location', a.location,
        'quantity', oa.quantity, 'redeemed', oa.redeemed) ORDER BY a.name, v.name)
        FROM order_add_ons oa JOIN add_ons a ON a.id = oa.add_on_id JOIN add_on_variants v ON v.id = oa.variant_id
        JOIN orders o ON o.id = oa.order_id AND o.status = 'paid'
        WHERE oa.order_id = k.order_id AND a.redemption <> 'none'), '[]')::jsonb AS add_ons
FROM tickets k
JOIN event_occurrences d ON d.id = k.date_id
JOIN ticket_tiers t ON t.id = k.tier_id
JOIN users h ON h.id = k.holder_id
WHERE k.event_id = sqlc.arg('event_id')::uuid AND k.code = sqlc.arg('code')::text;

-- name: PurchaseRefundCheck :one
-- What refunding the purchase a ticket came from would mean, and whether it
-- can be done: the organizer's paid purchase, on a date still to come, that
-- nobody has resold or listed, not refunded already.
SELECT o.id AS order_id, o.status, o.kind, o.total_kobo, o.processor_fee_kobo, d.ends_at, d.status AS date_status,
    e.organizer_id, e.status AS event_status, e.name AS event_name, e.timezone, d.starts_at,
    (SELECT count(*) FROM tickets t WHERE t.order_id = o.id AND t.status = 'valid')::integer AS valid_tickets,
    (SELECT count(*) FROM tickets t WHERE t.order_id = o.id)::integer AS all_tickets,
    EXISTS (SELECT 1 FROM resale_listings rl JOIN tickets t ON t.id = rl.ticket_id
            WHERE t.order_id = o.id AND rl.status IN ('listed', 'sold')) AS resale,
    EXISTS (SELECT 1 FROM refunds r WHERE r.order_id = o.id) AS refunded,
    u.email AS buyer_email, COALESCE(NULLIF(o.attendee_name, ''), u.full_name)::text AS buyer_name
FROM tickets k
JOIN orders o ON o.id = k.order_id
JOIN events e ON e.id = o.event_id
JOIN event_occurrences d ON d.id = o.date_id
JOIN users u ON u.id = o.buyer_id
WHERE k.id = sqlc.arg('ticket_id')::uuid;

-- name: RefundPurchase :one
-- Refunds a whole purchase: its tickets stop working, their seats go back
-- on sale, and the money is queued for Paystack like a cancellation's.
-- The organizer bears what Paystack keeps (see RefundOrderMoney).
WITH o AS (
    SELECT id, total_kobo FROM orders
    WHERE id = sqlc.arg('order_id')::uuid AND status = 'paid' AND kind = 'purchase'
      AND NOT EXISTS (SELECT 1 FROM refunds r WHERE r.order_id = orders.id)
    FOR UPDATE
), off AS (
    UPDATE tickets t SET status = 'refunded', updated_at = now() FROM o
    WHERE t.order_id = o.id AND t.status = 'valid'
    RETURNING t.date_id, t.tier_id
), seats AS (
    UPDATE tier_sales ts SET sold = GREATEST(ts.sold - c.n, 0)
    FROM (SELECT date_id, tier_id, count(*)::integer AS n FROM off GROUP BY date_id, tier_id) c
    WHERE ts.occurrence_id = c.date_id AND ts.tier_id = c.tier_id
), owed AS (
    INSERT INTO refunds (order_id, amount_kobo, reason)
    SELECT o.id, o.total_kobo, 'organizer_refund' FROM o WHERE o.total_kobo > 0
    RETURNING amount_kobo
)
SELECT (SELECT count(*) FROM o)::integer AS found, (SELECT count(*) FROM off)::integer AS tickets,
    COALESCE((SELECT amount_kobo FROM owed), 0)::bigint AS refund_kobo;

-- name: SavedResaleToNotify :many
-- People who saved an event whose date is sold out, to tell that resale
-- tickets for it went up since they last heard (or saved it), at most once
-- an hour each and one date per event (the soonest). Not their own
-- listings, nor across a block; not if they already hold a ticket for that
-- date, nor if they're on its waitlist (which tells them already). Marked as
-- told in the same statement.
WITH fresh AS (
    SELECT s.user_id, s.event_id, l.date_id, d.starts_at, count(*)::integer AS fresh
    FROM saved_events s
    JOIN events e ON e.id = s.event_id AND e.status = 'published' AND e.resale_enabled
    JOIN resale_listings l ON l.event_id = s.event_id AND l.status = 'listed' AND l.seller_id <> s.user_id
         AND l.created_at > COALESCE(s.resale_told_at, s.created_at)
    JOIN event_occurrences d ON d.id = l.date_id AND d.status = 'scheduled' AND d.ends_at > now()
    WHERE (s.resale_told_at IS NULL OR s.resale_told_at < now() - interval '1 hour')
      -- Sold out: no tier still to sell, or selling, has a seat left.
      AND NOT EXISTS (
          SELECT 1 FROM ticket_tiers t
          LEFT JOIN tier_sales ts ON ts.tier_id = t.id AND ts.occurrence_id = d.id
          WHERE t.event_id = e.id AND (t.available_until IS NULL OR t.available_until > now())
            AND COALESCE(ts.sold, 0) + COALESCE(ts.held, 0) < t.quantity)
      AND NOT EXISTS (SELECT 1 FROM blocks b WHERE (b.blocker_id = l.seller_id AND b.blocked_id = s.user_id)
                                              OR (b.blocker_id = s.user_id AND b.blocked_id = l.seller_id))
      AND NOT EXISTS (SELECT 1 FROM tickets k WHERE k.date_id = d.id AND k.holder_id = s.user_id AND k.status = 'valid')
      AND NOT EXISTS (SELECT 1 FROM waitlist_entries w WHERE w.date_id = d.id AND w.user_id = s.user_id)
    GROUP BY s.user_id, s.event_id, l.date_id, d.starts_at
), due AS (
    SELECT DISTINCT ON (user_id, event_id) * FROM fresh ORDER BY user_id, event_id, starts_at
)
UPDATE saved_events s SET resale_told_at = now()
FROM due, users u, events e
WHERE s.user_id = due.user_id AND s.event_id = due.event_id
  AND u.id = s.user_id AND u.deleted_at IS NULL AND e.id = s.event_id
RETURNING u.id AS user_id, e.id AS event_id, e.name AS event_name, due.date_id, due.starts_at, e.timezone, due.fresh;

-- name: TicketCodesDue :many
-- Tickets for dates starting within the hour whose current code hasn't been
-- emailed to whoever holds them, marked as sent in the same statement. A
-- ticket bought or received inside that hour is picked up on the next run.
WITH due AS (
    SELECT k.id FROM tickets k
    JOIN event_occurrences d ON d.id = k.date_id AND d.status = 'scheduled'
        AND d.starts_at > now() AND d.starts_at <= now() + interval '1 hour'
    JOIN events e ON e.id = k.event_id AND e.status = 'published'
    WHERE k.status = 'valid' AND k.code_emailed_version IS DISTINCT FROM k.barcode_version
    ORDER BY d.starts_at, k.date_id, k.holder_id
    LIMIT 500 FOR UPDATE OF k SKIP LOCKED
), sent AS (
    UPDATE tickets k SET code_emailed_version = k.barcode_version FROM due WHERE k.id = due.id
    RETURNING k.id, k.code, k.barcode_version, k.date_id, k.event_id, k.tier_id, k.holder_id, k.attendee_name
)
SELECT s.id, s.code, s.barcode_version, s.date_id, s.holder_id, s.attendee_name, t.name AS tier_name,
    u.email, e.name AS event_name, e.address, e.timezone, d.starts_at
FROM sent s
JOIN users u ON u.id = s.holder_id AND u.deleted_at IS NULL
JOIN events e ON e.id = s.event_id
JOIN event_occurrences d ON d.id = s.date_id
JOIN ticket_tiers t ON t.id = s.tier_id
ORDER BY s.date_id, s.holder_id, s.code;

-- name: MyAcceptedOffers :many
-- Resale tickets set aside for someone whose offer the seller accepted, until
-- their time to pay runs out. paying: they've started, and it isn't confirmed.
SELECT l.id AS listing_id, e.id AS event_id, e.name AS event_name, e.image_url, d.starts_at, e.timezone, t.name AS tier_name,
    b.amount_kobo, e.platform_fee_bps, e.platform_fee_flat_kobo, e.currency, l.reserved_until,
    COALESCE(l.held_until > now(), false)::boolean AS paying
FROM resale_bids b
JOIN resale_listings l ON l.id = b.listing_id AND l.reserved_bid_id = b.id AND l.status = 'listed' AND l.reserved_until > now()
JOIN events e ON e.id = l.event_id AND e.status = 'published' AND e.resale_enabled
JOIN event_occurrences d ON d.id = l.date_id AND d.status = 'scheduled' AND d.ends_at > now()
JOIN ticket_tiers t ON t.id = l.tier_id
WHERE b.bidder_id = sqlc.arg('bidder_id')::uuid AND b.status = 'accepted'
ORDER BY l.reserved_until;
