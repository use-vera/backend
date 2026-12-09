-- +goose Up

-- Going together: someone gathers friends for one date of an event, sends
-- them tickets they bought, and each friend can pay them back. The group
-- has its own chat.
CREATE TABLE together_groups (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id        uuid        NOT NULL REFERENCES events (id),
    date_id         uuid        NOT NULL REFERENCES event_occurrences (id),
    owner_id        uuid        NOT NULL REFERENCES users (id),
    conversation_id uuid        NOT NULL UNIQUE REFERENCES conversations (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    -- One group per person per date: opening it again finds it.
    UNIQUE (owner_id, date_id)
);

-- Everyone in or asked into a group, the owner included (as joined).
CREATE TABLE together_members (
    group_id         uuid        NOT NULL REFERENCES together_groups (id) ON DELETE CASCADE,
    user_id          uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    status           text        NOT NULL CHECK (status IN ('invited', 'joined', 'declined', 'left')),
    invited_at       timestamptz NOT NULL DEFAULT now(),
    responded_at     timestamptz,
    last_reminded_at timestamptz,
    PRIMARY KEY (group_id, user_id)
);

CREATE INDEX together_members_user_idx ON together_members (user_id) WHERE status IN ('invited', 'joined');

-- A ticket the owner sent a friend, and whether the friend has paid for it.
--   open: they owe it. on_me: the owner waived it (or it was free).
--   paid: they paid, and the owner has the money. refunded: the date was
--   called off and they got it back. cancelled: the ticket went elsewhere,
--   or the date was called off before they paid.
CREATE TABLE together_shares (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    group_id           uuid        NOT NULL REFERENCES together_groups (id),
    ticket_id          uuid        NOT NULL REFERENCES tickets (id),
    transfer_id        uuid        NOT NULL REFERENCES ticket_transfers (id),
    owner_id           uuid        NOT NULL REFERENCES users (id),
    member_id          uuid        NOT NULL REFERENCES users (id),
    -- What the owner paid for the ticket, and so what they get back.
    amount_kobo        bigint      NOT NULL CHECK (amount_kobo >= 0),
    -- Paystack's charge on the payback, which the friend pays on top.
    fee_kobo           bigint      NOT NULL DEFAULT 0 CHECK (fee_kobo >= 0),
    currency           text        NOT NULL DEFAULT 'NGN',
    status             text        NOT NULL DEFAULT 'open'
                           CHECK (status IN ('open', 'on_me', 'paid', 'refund_due', 'refunded', 'cancelled')),
    payment_reference  text        UNIQUE,
    authorization_url  text,
    processor_fee_kobo bigint      CHECK (processor_fee_kobo >= 0),
    last_nudged_at     timestamptz,
    paid_at            timestamptz,
    refunded_at        timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now()
);

-- A ticket has one live share at a time.
CREATE UNIQUE INDEX together_shares_live_idx ON together_shares (ticket_id) WHERE status IN ('open', 'on_me', 'paid');
CREATE INDEX together_shares_group_idx ON together_shares (group_id, created_at);
CREATE INDEX together_shares_refund_idx ON together_shares (status) WHERE status IN ('open', 'paid', 'refund_due');

-- A payback is money from outside into the owner's available balance (it
-- can be withdrawn straight away); a refund of one takes it back out.
ALTER TABLE ledger_entries ADD COLUMN together_share_id uuid REFERENCES together_shares (id);
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'resale', 'fee', 'processor_fee',
    'settlement', 'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned', 'featured',
    'payback', 'payback_refund'));

-- +goose Down
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'resale', 'fee', 'processor_fee',
    'settlement', 'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned', 'featured'));
ALTER TABLE ledger_entries DROP COLUMN together_share_id;
DROP TABLE together_shares;
DROP TABLE together_members;
DROP TABLE together_groups;
