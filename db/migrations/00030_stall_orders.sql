-- +goose Up

-- Phase 2 of vendors: ticket holders order from stalls while the event is
-- on, and collect with a code (strategy/vendors-and-wallet-passes.md).

-- The date a stall is open for. Closing clears it; a date ending closes it
-- by itself, so a stall never opens for next week's date by accident.
ALTER TABLE stalls ADD COLUMN open_date_id uuid REFERENCES event_occurrences (id);
-- Orders are called out by number, counting up per stall.
ALTER TABLE stalls ADD COLUMN last_order_number integer NOT NULL DEFAULT 0;

-- What a vendor changes about an item for one event. Without a row the
-- item is on the menu: a vendor only says what they aren't bringing, or
-- what has run out.
CREATE TABLE stall_menu_changes (
    stall_id uuid    NOT NULL REFERENCES stalls (id) ON DELETE CASCADE,
    item_id  uuid    NOT NULL REFERENCES vendor_items (id) ON DELETE CASCADE,
    offered  boolean NOT NULL DEFAULT true,
    sold_out boolean NOT NULL DEFAULT false,
    PRIMARY KEY (stall_id, item_id)
);

-- One person's order at one stall. The buyer pays the items plus Paystack's
-- charge; the vendor gets the full price of the items.
--   pending     stock held while they pay
--   paid        the vendor has it
--   preparing   being made
--   ready       waiting at the stall (or: your turn, for a service)
--   collected   handed over
--   expired, cancelled: never paid, the hold went back
--   refund_due, refunded: the money is going, or has gone, back
CREATE TABLE stall_orders (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    stall_id            uuid        NOT NULL REFERENCES stalls (id),
    event_id            uuid        NOT NULL REFERENCES events (id),
    date_id             uuid        NOT NULL REFERENCES event_occurrences (id),
    organizer_id        uuid        NOT NULL REFERENCES users (id),
    vendor_owner_id     uuid        NOT NULL REFERENCES users (id),
    buyer_id            uuid        NOT NULL REFERENCES users (id),
    status              text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'paid', 'preparing', 'ready', 'collected',
                                        'expired', 'cancelled', 'refund_due', 'refunded')),
    -- Given when it's paid.
    number              integer,
    -- What the buyer shows at the stall: 6 Crockford characters.
    code                text        NOT NULL CHECK (code ~ '^[0-9A-HJKMNP-TV-Z]{6}$'),
    note                text        NOT NULL DEFAULT '' CHECK (char_length(note) <= 200),
    items_kobo          bigint      NOT NULL CHECK (items_kobo > 0),
    processing_fee_kobo bigint      NOT NULL CHECK (processing_fee_kobo >= 0),
    amount_kobo         bigint      NOT NULL CHECK (amount_kobo = items_kobo + processing_fee_kobo),
    currency            text        NOT NULL DEFAULT 'NGN',
    payment_reference   text        NOT NULL UNIQUE,
    authorization_url   text,
    idempotency_key     text        CHECK (char_length(idempotency_key) <= 100),
    processor_fee_kobo  bigint      NOT NULL DEFAULT 0,
    -- Who a refund is down to, and so who covers what Paystack keeps: the
    -- vendor (couldn't fulfil it), the organiser (called the event off), or
    -- late (paid after the hold had gone: Vera covers it).
    refund_cause        text        CHECK (refund_cause IN ('vendor', 'organizer', 'late')),
    refund_reason       text        NOT NULL DEFAULT '' CHECK (char_length(refund_reason) <= 300),
    refund_attempts     integer     NOT NULL DEFAULT 0,
    expires_at          timestamptz NOT NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    paid_at             timestamptz,
    preparing_at        timestamptz,
    ready_at            timestamptz,
    collected_at        timestamptz,
    refunded_at         timestamptz,
    settled_at          timestamptz,
    UNIQUE (buyer_id, idempotency_key),
    UNIQUE (stall_id, code)
);
CREATE INDEX stall_orders_stall_idx ON stall_orders (stall_id, status, paid_at);
CREATE INDEX stall_orders_buyer_idx ON stall_orders (buyer_id, created_at DESC);
CREATE INDEX stall_orders_pending_idx ON stall_orders (expires_at) WHERE status = 'pending';
CREATE INDEX stall_orders_refund_idx ON stall_orders (id) WHERE status = 'refund_due';
CREATE INDEX stall_orders_unsettled_idx ON stall_orders (date_id) WHERE status IN ('paid', 'preparing', 'ready', 'collected') AND settled_at IS NULL;

-- What was ordered, as it was named and priced then. The variant is kept
-- only to give stock back.
CREATE TABLE stall_order_items (
    order_id     uuid    NOT NULL REFERENCES stall_orders (id) ON DELETE CASCADE,
    position     integer NOT NULL,
    item_id      uuid    NOT NULL REFERENCES vendor_items (id),
    variant_id   uuid    REFERENCES vendor_item_variants (id) ON DELETE SET NULL,
    kind         text    NOT NULL,
    name         text    NOT NULL,
    variant_name text    NOT NULL,
    adult_only   boolean NOT NULL,
    unit_kobo    bigint  NOT NULL CHECK (unit_kobo > 0),
    quantity     integer NOT NULL CHECK (quantity BETWEEN 1 AND 20),
    PRIMARY KEY (order_id, position)
);
CREATE INDEX stall_order_items_variant_idx ON stall_order_items (variant_id) WHERE variant_id IS NOT NULL;

-- An order as both sides see it.
CREATE VIEW stall_order_cards AS
SELECT o.id, o.stall_id, o.event_id, o.date_id, o.vendor_owner_id, o.buyer_id, o.status, o.number, o.code, o.note, o.items_kobo,
    o.processing_fee_kobo, o.amount_kobo, o.payment_reference, o.authorization_url, o.refund_reason, o.expires_at, o.created_at,
    o.paid_at, o.ready_at, o.collected_at, o.settled_at,
    v.name AS vendor_name, v.logo_url AS vendor_logo_url, e.name AS event_name, b.full_name AS buyer_name,
    (SELECT jsonb_agg(jsonb_build_object('name', i.name, 'variant', i.variant_name, 'kind', i.kind, 'adultOnly', i.adult_only,
                                         'unitKobo', i.unit_kobo, 'quantity', i.quantity) ORDER BY i.position)
     FROM stall_order_items i WHERE i.order_id = o.id)::jsonb AS items
FROM stall_orders o
JOIN stalls s ON s.id = o.stall_id
JOIN vendors v ON v.id = s.vendor_id
JOIN events e ON e.id = o.event_id
JOIN users b ON b.id = o.buyer_id;

ALTER TABLE ledger_entries ADD COLUMN stall_order_id uuid REFERENCES stall_orders (id);
CREATE INDEX ledger_stall_order_idx ON ledger_entries (stall_order_id) WHERE stall_order_id IS NOT NULL;
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'resale', 'fee', 'processor_fee',
    'settlement', 'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned', 'featured',
    'payback', 'payback_refund', 'stall_fee', 'stall_sale'));

-- +goose Down
-- Ledger rows are never deleted, so rolling back after a stall sale fails
-- on purpose (the kind check won't accept them).
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'resale', 'fee', 'processor_fee',
    'settlement', 'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned', 'featured',
    'payback', 'payback_refund', 'stall_fee'));
DROP INDEX ledger_stall_order_idx;
ALTER TABLE ledger_entries DROP COLUMN stall_order_id;
DROP VIEW stall_order_cards;
DROP TABLE stall_order_items;
DROP TABLE stall_orders;
DROP TABLE stall_menu_changes;
ALTER TABLE stalls DROP COLUMN last_order_number;
ALTER TABLE stalls DROP COLUMN open_date_id;
