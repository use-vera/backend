-- +goose Up

-- Organizers pay to have an event featured on Home for some days. Each day
-- (in Lagos) has a fixed number of places.
CREATE TABLE featured_bookings (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id           uuid        NOT NULL REFERENCES events (id),
    organizer_id       uuid        NOT NULL REFERENCES users (id),
    first_day          date        NOT NULL,
    days               integer     NOT NULL CHECK (days BETWEEN 1 AND 30),
    amount_kobo        bigint      NOT NULL CHECK (amount_kobo > 0),
    currency           text        NOT NULL DEFAULT 'NGN',
    -- pending: places held while paying. paid: featured. expired /
    -- cancelled: places given back. refund_due: paid after the places were
    -- gone; refunded: the money went back.
    status             text        NOT NULL DEFAULT 'pending'
                           CHECK (status IN ('pending', 'paid', 'expired', 'cancelled', 'refund_due', 'refunded')),
    payment_reference  text        NOT NULL UNIQUE,
    authorization_url  text,
    processor_fee_kobo bigint      NOT NULL DEFAULT 0,
    expires_at         timestamptz NOT NULL,
    paid_at            timestamptz,
    refund_attempts    integer     NOT NULL DEFAULT 0,
    created_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX featured_bookings_event_idx ON featured_bookings (event_id, created_at DESC);
CREATE INDEX featured_bookings_pending_idx ON featured_bookings (expires_at) WHERE status = 'pending';

-- How many places each day has taken; the check is what stops a day
-- being oversold, even with many bookings at once.
CREATE TABLE featured_days (
    day   date    PRIMARY KEY,
    taken integer NOT NULL CHECK (taken BETWEEN 0 AND 10)
);

-- Which events have which days (held or paid). An event has a day once.
CREATE TABLE featured_slots (
    day        date NOT NULL,
    event_id   uuid NOT NULL REFERENCES events (id),
    booking_id uuid NOT NULL REFERENCES featured_bookings (id),
    PRIMARY KEY (day, event_id)
);
CREATE INDEX featured_slots_booking_idx ON featured_slots (booking_id);

ALTER TABLE ledger_entries ADD COLUMN featured_booking_id uuid REFERENCES featured_bookings (id);
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'resale', 'fee', 'processor_fee',
    'settlement', 'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned', 'featured'));

-- +goose Down
-- Ledger rows are never deleted, so rolling back after a featured booking
-- was paid for fails on purpose (the kind check won't accept them).
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'resale', 'fee', 'processor_fee',
    'settlement', 'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned'));
ALTER TABLE ledger_entries DROP COLUMN featured_booking_id;
DROP TABLE featured_slots;
DROP TABLE featured_days;
DROP TABLE featured_bookings;
