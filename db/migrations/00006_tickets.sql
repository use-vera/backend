-- +goose Up

-- Seats someone is paying for right now. A checkout moves seats into held
-- in one statement that can't oversell; paying moves them to sold, and an
-- order that runs out of time gives them back.
ALTER TABLE tier_sales ADD COLUMN held integer NOT NULL DEFAULT 0 CHECK (held >= 0);

-- One checkout: some seats of one tier, for one date.
CREATE TABLE orders (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    buyer_id          uuid        NOT NULL REFERENCES users (id),
    event_id          uuid        NOT NULL REFERENCES events (id),
    date_id           uuid        NOT NULL REFERENCES event_occurrences (id),
    tier_id           uuid        NOT NULL REFERENCES ticket_tiers (id),
    quantity          smallint    NOT NULL CHECK (quantity BETWEEN 1 AND 10),
    -- pending: seats held, waiting on payment. paid: tickets issued.
    -- expired / cancelled: seats given back. refund_due: money arrived after
    -- the seats were gone; refunded with the door milestone.
    status            text        NOT NULL DEFAULT 'pending'
                          CHECK (status IN ('pending', 'paid', 'expired', 'cancelled', 'refund_due')),
    -- Prices are worked out here and frozen on the order, per seat, in kobo.
    unit_base_kobo    bigint      NOT NULL CHECK (unit_base_kobo >= 0),
    unit_fee_kobo     bigint      NOT NULL CHECK (unit_fee_kobo >= 0),
    unit_total_kobo   bigint      NOT NULL CHECK (unit_total_kobo >= 0),
    total_kobo        bigint      NOT NULL CHECK (total_kobo >= 0),
    fee_mode          text        NOT NULL,
    platform_fee_bps  integer     NOT NULL,
    currency          text        NOT NULL DEFAULT 'NGN',
    attendee_name     text        NOT NULL DEFAULT '' CHECK (char_length(attendee_name) <= 140),
    -- Paystack's reference for this payment; free orders have none.
    payment_reference text        UNIQUE,
    authorization_url text,
    access_code       text,
    -- A retried "Pay" with the same key gets the same order, not a second one.
    idempotency_key   text        CHECK (char_length(idempotency_key) <= 100),
    expires_at        timestamptz NOT NULL,
    paid_at           timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (buyer_id, idempotency_key)
);

CREATE INDEX orders_buyer_idx ON orders (buyer_id, created_at DESC);
CREATE INDEX orders_pending_expiry_idx ON orders (expires_at) WHERE status = 'pending';

-- One row per seat. A ticket is for exactly one date and only works at its
-- door while that date's window is open.
CREATE TABLE tickets (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Short code people can read out at the door: 8 Crockford characters.
    code            text        NOT NULL UNIQUE CHECK (code ~ '^[0-9A-HJKMNP-TV-Z]{8}$'),
    order_id        uuid        NOT NULL REFERENCES orders (id),
    event_id        uuid        NOT NULL REFERENCES events (id),
    date_id         uuid        NOT NULL REFERENCES event_occurrences (id),
    tier_id         uuid        NOT NULL REFERENCES ticket_tiers (id),
    buyer_id        uuid        NOT NULL REFERENCES users (id),
    -- Who holds it now. Sending a ticket (door milestone) changes this.
    holder_id       uuid        NOT NULL REFERENCES users (id),
    status          text        NOT NULL DEFAULT 'valid' CHECK (status IN ('valid', 'used', 'cancelled', 'refunded')),
    attendee_name   text        NOT NULL DEFAULT '',
    unit_base_kobo  bigint      NOT NULL,
    unit_fee_kobo   bigint      NOT NULL,
    unit_total_kobo bigint      NOT NULL,
    used_at         timestamptz,
    used_by         uuid        REFERENCES users (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    CHECK ((status = 'used') = (used_at IS NOT NULL))
);

-- The wallet: someone's tickets by date.
CREATE INDEX tickets_holder_idx ON tickets (holder_id, date_id);
-- The door: every ticket for a date, and check-in by id within it.
CREATE INDEX tickets_door_idx ON tickets (date_id, status);
CREATE INDEX tickets_order_idx ON tickets (order_id);

-- What Paystack told us, for the record and for finding problems later.
-- Kept to what matters: no card or customer details.
CREATE TABLE payment_events (
    id          bigserial PRIMARY KEY,
    provider    text        NOT NULL DEFAULT 'paystack',
    source      text        NOT NULL CHECK (source IN ('webhook', 'verify')),
    event_type  text        NOT NULL,
    reference   text        NOT NULL,
    status      text        NOT NULL,
    amount_kobo bigint,
    currency    text,
    outcome     text        NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX payment_events_reference_idx ON payment_events (reference);

-- +goose Down
DROP TABLE payment_events;
DROP TABLE tickets;
DROP TABLE orders;
ALTER TABLE tier_sales DROP COLUMN held;
