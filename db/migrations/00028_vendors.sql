-- +goose Up

-- Independent vendors who sell at events. Phase 1: vendors and their
-- catalogue, each event's stall plan, organisers inviting vendors (or
-- vendors asking to join), and the vendor paying the stall fee. Selling to
-- attendees comes in phase 2 (strategy/vendors-and-wallet-passes.md).

-- A vendor is a business run by one Vera account. Its money goes to that
-- account's wallet, paid out to the account's payout account.
CREATE TABLE vendors (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id    uuid        NOT NULL UNIQUE REFERENCES users (id),
    name        text        NOT NULL CHECK (char_length(name) BETWEEN 2 AND 80),
    bio         text        NOT NULL DEFAULT '' CHECK (char_length(bio) <= 600),
    city        text        NOT NULL DEFAULT '' CHECK (char_length(city) <= 60),
    -- What they sell: food, drinks, fashion, art, beauty, services, other.
    categories  text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(categories) BETWEEN 1 AND 4),
    logo_url    text        NOT NULL DEFAULT '',
    photos      text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(photos) <= 8),
    instagram   text        NOT NULL DEFAULT '' CHECK (char_length(instagram) <= 40),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX vendors_name_trgm_idx ON vendors USING gin (name gin_trgm_ops);
CREATE INDEX vendors_categories_idx ON vendors USING gin (categories);

-- What a vendor sells. The kind decides how an order is handed over:
-- made to order (prepared, then ready), ready stock (counted per variant),
-- or a service (a queue). Archived items stay for old orders.
CREATE TABLE vendor_items (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    vendor_id   uuid        NOT NULL REFERENCES vendors (id),
    kind        text        NOT NULL CHECK (kind IN ('made_to_order', 'ready_stock', 'service')),
    name        text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 80),
    description text        NOT NULL DEFAULT '' CHECK (char_length(description) <= 400),
    photo_url   text        NOT NULL DEFAULT '',
    price_kobo  bigint      NOT NULL CHECK (price_kobo BETWEEN 10000 AND 100000000),
    adult_only  boolean     NOT NULL DEFAULT false,
    sort_order  integer     NOT NULL DEFAULT 0,
    archived_at timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX vendor_items_vendor_idx ON vendor_items (vendor_id, sort_order) WHERE archived_at IS NULL;

-- Sizes, colours or portions. Every item has at least one. Stock is
-- counted for ready-stock items; null means not counted.
CREATE TABLE vendor_item_variants (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    item_id     uuid    NOT NULL REFERENCES vendor_items (id) ON DELETE CASCADE,
    name        text    NOT NULL CHECK (char_length(name) BETWEEN 1 AND 40),
    stock       integer CHECK (stock IS NULL OR stock BETWEEN 0 AND 100000),
    sort_order  integer NOT NULL DEFAULT 0
);
CREATE INDEX vendor_item_variants_item_idx ON vendor_item_variants (item_id, sort_order);

-- An event's stall plan: whether vendors may ask to join, and when the
-- stall fee must be paid by.
CREATE TABLE stall_plans (
    event_id         uuid PRIMARY KEY REFERENCES events (id),
    accepts_requests boolean     NOT NULL DEFAULT false,
    pay_by           timestamptz NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now()
);

-- The kinds of stall an event offers, how many, and what each costs.
-- Taken counts stalls paid for or being paid for; the check stops a type
-- being oversold even with many vendors paying at once.
CREATE TABLE stall_types (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id    uuid    NOT NULL REFERENCES events (id),
    name        text    NOT NULL CHECK (char_length(name) BETWEEN 2 AND 60),
    category    text    NOT NULL CHECK (category IN ('food', 'drinks', 'fashion', 'art', 'beauty', 'services', 'other')),
    fee_kobo    bigint  NOT NULL CHECK (fee_kobo BETWEEN 0 AND 1000000000),
    quantity    integer NOT NULL CHECK (quantity BETWEEN 1 AND 500),
    taken       integer NOT NULL DEFAULT 0 CHECK (taken >= 0 AND taken <= quantity),
    includes    text    NOT NULL DEFAULT '' CHECK (char_length(includes) <= 300),
    sort_order  integer NOT NULL DEFAULT 0,
    archived_at timestamptz
);
CREATE INDEX stall_types_event_idx ON stall_types (event_id, sort_order);

-- A vendor at an event, from the first invitation or request to the end.
--   invited          the organiser invited them; the vendor decides
--   requested        the vendor asked; the organiser decides
--   awaiting_payment accepted on both sides; the vendor pays the fee
--   confirmed        paid (or free): the stall is theirs
--   declined, expired, withdrawn, removed, cancelled: closed
CREATE TABLE stalls (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id       uuid        NOT NULL REFERENCES events (id),
    vendor_id      uuid        NOT NULL REFERENCES vendors (id),
    stall_type_id  uuid        NOT NULL REFERENCES stall_types (id),
    origin         text        NOT NULL CHECK (origin IN ('invite', 'request')),
    status         text        NOT NULL CHECK (status IN ('invited', 'requested', 'awaiting_payment', 'confirmed',
                                   'declined', 'expired', 'withdrawn', 'removed', 'cancelled')),
    -- The organiser's note with an invitation, the vendor's pitch with a request.
    note           text        NOT NULL DEFAULT '' CHECK (char_length(note) <= 600),
    closed_reason  text        NOT NULL DEFAULT '' CHECK (char_length(closed_reason) <= 300),
    pay_by         timestamptz NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    responded_at   timestamptz,
    confirmed_at   timestamptz,
    closed_at      timestamptz
);
-- One open relationship per vendor and event.
CREATE UNIQUE INDEX stalls_open_idx ON stalls (event_id, vendor_id)
    WHERE status IN ('invited', 'requested', 'awaiting_payment', 'confirmed');
CREATE INDEX stalls_event_idx ON stalls (event_id, status, created_at DESC);
CREATE INDEX stalls_vendor_idx ON stalls (vendor_id, created_at DESC);
CREATE INDEX stalls_due_idx ON stalls (pay_by) WHERE status IN ('invited', 'requested', 'awaiting_payment');

-- Paying a stall fee. The vendor pays the fee plus Vera's fee on top; the
-- organiser gets the fee. A place is held while the vendor is on Paystack.
--   pending   held while paying
--   paid      the stall is confirmed
--   expired, cancelled: the hold went back unpaid
--   refund_due, refunded: money going back (withdrawn, removed, event
--   called off, or paid too late)
CREATE TABLE stall_payments (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    stall_id           uuid        NOT NULL REFERENCES stalls (id),
    event_id           uuid        NOT NULL REFERENCES events (id),
    organizer_id       uuid        NOT NULL REFERENCES users (id),
    vendor_owner_id    uuid        NOT NULL REFERENCES users (id),
    fee_kobo           bigint      NOT NULL CHECK (fee_kobo > 0),
    vera_fee_kobo      bigint      NOT NULL CHECK (vera_fee_kobo >= 0),
    amount_kobo        bigint      NOT NULL CHECK (amount_kobo = fee_kobo + vera_fee_kobo),
    currency           text        NOT NULL DEFAULT 'NGN',
    status             text        NOT NULL DEFAULT 'pending'
                           CHECK (status IN ('pending', 'paid', 'expired', 'cancelled', 'refund_due', 'refunded')),
    payment_reference  text        NOT NULL UNIQUE,
    authorization_url  text,
    processor_fee_kobo bigint      NOT NULL DEFAULT 0,
    -- Who a refund is down to: the vendor (withdrew: Paystack's fee is
    -- kept back), the organiser (removed them or called the event off:
    -- the vendor gets it all and the organiser covers Paystack's fee), or
    -- late (paid after the place had gone: Vera covers it).
    refund_cause       text        CHECK (refund_cause IN ('vendor', 'organizer', 'late')),
    refund_kobo        bigint      NOT NULL DEFAULT 0,
    refund_attempts    integer     NOT NULL DEFAULT 0,
    expires_at         timestamptz NOT NULL,
    paid_at            timestamptz,
    settled_at         timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX stall_payments_stall_idx ON stall_payments (stall_id, created_at DESC);
CREATE INDEX stall_payments_pending_idx ON stall_payments (expires_at) WHERE status = 'pending';
CREATE INDEX stall_payments_unsettled_idx ON stall_payments (event_id) WHERE status = 'paid' AND settled_at IS NULL;

-- Vendors an organiser is considering.
CREATE TABLE vendor_shortlists (
    organizer_id uuid        NOT NULL REFERENCES users (id),
    vendor_id    uuid        NOT NULL REFERENCES vendors (id),
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (organizer_id, vendor_id)
);

ALTER TABLE ledger_entries ADD COLUMN stall_payment_id uuid REFERENCES stall_payments (id);
CREATE INDEX ledger_stall_payment_idx ON ledger_entries (stall_payment_id) WHERE stall_payment_id IS NOT NULL;
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'resale', 'fee', 'processor_fee',
    'settlement', 'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned', 'featured',
    'payback', 'payback_refund', 'stall_fee'));

-- +goose Down
-- Ledger rows are never deleted, so rolling back after a stall fee was paid
-- fails on purpose (the kind check won't accept them).
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'resale', 'fee', 'processor_fee',
    'settlement', 'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned', 'featured',
    'payback', 'payback_refund'));
DROP INDEX ledger_stall_payment_idx;
ALTER TABLE ledger_entries DROP COLUMN stall_payment_id;
DROP TABLE vendor_shortlists;
DROP TABLE stall_payments;
DROP TABLE stalls;
DROP TABLE stall_types;
DROP TABLE stall_plans;
DROP TABLE vendor_item_variants;
DROP TABLE vendor_items;
DROP TABLE vendors;
