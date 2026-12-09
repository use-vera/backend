-- +goose Up

-- Vera's fee is a percentage plus a fixed amount per ticket, both frozen on
-- the event when it is created so a later change never reprices it.
ALTER TABLE events ADD COLUMN platform_fee_flat_kobo bigint NOT NULL DEFAULT 10000
    CHECK (platform_fee_flat_kobo BETWEEN 0 AND 1000000);

ALTER TABLE orders
    -- Vera's whole cut of the order (tickets and extras), worked out at checkout.
    ADD COLUMN vera_fee_kobo      bigint NOT NULL DEFAULT 0 CHECK (vera_fee_kobo >= 0),
    -- What Paystack kept for processing the payment.
    ADD COLUMN processor_fee_kobo bigint NOT NULL DEFAULT 0 CHECK (processor_fee_kobo >= 0),
    -- When the organizer's share moved from pending to available.
    ADD COLUMN settled_at         timestamptz;

UPDATE orders o SET vera_fee_kobo = o.unit_fee_kobo * o.quantity
    + COALESCE((SELECT sum(a.unit_fee_kobo * a.quantity) FROM order_add_ons a WHERE a.order_id = o.id), 0);
-- Orders from before the wallet have no ledger entries to settle.
UPDATE orders SET settled_at = now() WHERE status = 'paid';

CREATE INDEX orders_to_settle_idx ON orders (date_id) WHERE status = 'paid' AND settled_at IS NULL;

-- The wallet is a double-entry ledger: every movement of money is a row
-- taking an amount from one account and putting it in another, so nothing
-- appears or vanishes. Balances are sums of these rows, never stored.
-- Accounts:
--   outside        buyers' cards and people's bank accounts
--   vera           Vera's revenue
--   paystack_fees  what Paystack kept
--   pending        a person's money from dates not yet settled (per event)
--   available      a person's money they can withdraw
--   in_flight      a person's withdrawal on its way to their bank
-- Rows are never changed or deleted; a mistake is put right with a new row.
CREATE TABLE ledger_entries (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- One happening (a sale, a refund, a withdrawal) is one or more rows
    -- sharing a transaction id.
    txn_id       uuid        NOT NULL,
    from_account text        NOT NULL CHECK (from_account IN ('outside', 'vera', 'paystack_fees', 'pending', 'available', 'in_flight')),
    from_user    uuid        REFERENCES users (id),
    to_account   text        NOT NULL CHECK (to_account IN ('outside', 'vera', 'paystack_fees', 'pending', 'available', 'in_flight')),
    to_user      uuid        REFERENCES users (id),
    amount_kobo  bigint      NOT NULL CHECK (amount_kobo > 0),
    currency     text        NOT NULL DEFAULT 'NGN',
    -- What it was, for people reading their wallet.
    kind         text        NOT NULL CHECK (kind IN ('sale', 'fee', 'processor_fee', 'settlement', 'refund',
                                 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned')),
    event_id     uuid        REFERENCES events (id),
    date_id      uuid        REFERENCES event_occurrences (id),
    order_id     uuid        REFERENCES orders (id),
    withdrawal_id uuid,
    created_at   timestamptz NOT NULL DEFAULT now(),
    -- A person's accounts name the person; Vera's and the outside world's don't.
    CHECK ((from_account IN ('pending', 'available', 'in_flight')) = (from_user IS NOT NULL)),
    CHECK ((to_account IN ('pending', 'available', 'in_flight')) = (to_user IS NOT NULL)),
    CHECK (from_account <> to_account OR from_user IS DISTINCT FROM to_user)
);
CREATE INDEX ledger_to_user_idx ON ledger_entries (to_user, to_account) INCLUDE (amount_kobo) WHERE to_user IS NOT NULL;
CREATE INDEX ledger_from_user_idx ON ledger_entries (from_user, from_account) INCLUDE (amount_kobo) WHERE from_user IS NOT NULL;
CREATE INDEX ledger_order_idx ON ledger_entries (order_id) WHERE order_id IS NOT NULL;
CREATE INDEX ledger_event_idx ON ledger_entries (event_id) WHERE event_id IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION ledger_is_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'ledger entries are never changed or deleted';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ledger_append_only BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_is_append_only();

-- Where a person's withdrawals go. Vera keeps only the last four digits of
-- the account number; Paystack holds the rest behind the recipient code.
CREATE TABLE payout_accounts (
    user_id        uuid PRIMARY KEY REFERENCES users (id),
    bank_code      text        NOT NULL,
    bank_name      text        NOT NULL,
    account_name   text        NOT NULL,
    account_last4  text        NOT NULL CHECK (account_last4 ~ '^[0-9]{4}$'),
    recipient_code text        NOT NULL,
    -- Withdrawals wait a while after the account changes, so someone who
    -- got into an account can't change it and empty the wallet at once.
    changed_at     timestamptz NOT NULL DEFAULT now(),
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE withdrawals (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         uuid        NOT NULL REFERENCES users (id),
    -- Taken from the wallet. Vera's fee comes out of it; the rest is sent.
    amount_kobo     bigint      NOT NULL CHECK (amount_kobo > 0),
    fee_kobo        bigint      NOT NULL CHECK (fee_kobo >= 0),
    -- What Paystack charges Vera for the transfer (with stamp duty).
    cost_kobo       bigint      NOT NULL CHECK (cost_kobo >= 0),
    sent_kobo       bigint      NOT NULL CHECK (sent_kobo > 0),
    currency        text        NOT NULL DEFAULT 'NGN',
    recipient_code  text        NOT NULL,
    bank_name       text        NOT NULL,
    account_name    text        NOT NULL,
    account_last4   text        NOT NULL,
    -- Paystack's reference; the same one is used on every try, so a retry
    -- can never send the money twice.
    reference       text        NOT NULL UNIQUE,
    -- queued: waiting to send. sending: Paystack has it. paid: arrived.
    -- failed: it didn't go through; the money is back in the wallet.
    status          text        NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'sending', 'paid', 'failed')),
    transfer_code   text,
    attempts        integer     NOT NULL DEFAULT 0,
    last_error      text        NOT NULL DEFAULT '',
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    idempotency_key text        CHECK (char_length(idempotency_key) <= 100),
    created_at      timestamptz NOT NULL DEFAULT now(),
    finished_at     timestamptz,
    CHECK (sent_kobo = amount_kobo - fee_kobo),
    UNIQUE (user_id, idempotency_key)
);
CREATE INDEX withdrawals_user_idx ON withdrawals (user_id, created_at DESC);
CREATE INDEX withdrawals_due_idx ON withdrawals (next_attempt_at) WHERE status IN ('queued', 'sending');

ALTER TABLE email_codes DROP CONSTRAINT email_codes_purpose_check;
ALTER TABLE email_codes ADD CONSTRAINT email_codes_purpose_check
    CHECK (purpose IN ('sign_in', 'email_change', 'account_delete', 'payout_account'));

-- +goose Down
DELETE FROM email_codes WHERE purpose = 'payout_account';
ALTER TABLE email_codes DROP CONSTRAINT email_codes_purpose_check;
ALTER TABLE email_codes ADD CONSTRAINT email_codes_purpose_check
    CHECK (purpose IN ('sign_in', 'email_change', 'account_delete'));
DROP TABLE withdrawals;
DROP TABLE payout_accounts;
DROP TABLE ledger_entries;
DROP FUNCTION ledger_is_append_only();
DROP INDEX orders_to_settle_idx;
ALTER TABLE orders DROP COLUMN settled_at, DROP COLUMN processor_fee_kobo, DROP COLUMN vera_fee_kobo;
ALTER TABLE events DROP COLUMN platform_fee_flat_kobo;
