-- +goose Up

-- Things sold alongside a ticket: parking, dinner, a shirt. Everything is
-- collected at the event (redemption says where), so there is no shipping.
CREATE TABLE add_ons (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id            uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    name                text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 60),
    description         text        NOT NULL DEFAULT '' CHECK (char_length(description) <= 180),
    price_kobo          bigint      NOT NULL CHECK (price_kobo BETWEEN 0 AND 1000000000 AND price_kobo % 100 = 0),
    redemption          text        NOT NULL DEFAULT 'door' CHECK (redemption IN ('door', 'desk', 'none')),
    -- Printed on the ticket so staff aren't asked where to go.
    location            text        NOT NULL DEFAULT '' CHECK (char_length(location) <= 120),
    max_per_ticket      smallint    NOT NULL DEFAULT 1 CHECK (max_per_ticket BETWEEN 1 AND 20),
    transfers_on_resale boolean     NOT NULL DEFAULT true,
    active              boolean     NOT NULL DEFAULT true,
    sort_order          integer     NOT NULL DEFAULT 0,
    created_at          timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX add_ons_event_idx ON add_ons (event_id, sort_order);

-- Every add-on has at least one variant ("" when it has no sizes). Stock is
-- per variant, and like tickets, per date.
CREATE TABLE add_on_variants (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    add_on_id  uuid     NOT NULL REFERENCES add_ons (id) ON DELETE CASCADE,
    name       text     NOT NULL DEFAULT '' CHECK (char_length(name) <= 40),
    stock      integer  NOT NULL CHECK (stock BETWEEN 0 AND 200000),
    sort_order integer  NOT NULL DEFAULT 0
);

CREATE INDEX add_on_variants_add_on_idx ON add_on_variants (add_on_id, sort_order);

CREATE TABLE add_on_sales (
    date_id    uuid    NOT NULL REFERENCES event_occurrences (id) ON DELETE CASCADE,
    variant_id uuid    NOT NULL REFERENCES add_on_variants (id) ON DELETE CASCADE,
    sold       integer NOT NULL DEFAULT 0 CHECK (sold >= 0),
    held       integer NOT NULL DEFAULT 0 CHECK (held >= 0),
    PRIMARY KEY (date_id, variant_id)
);

-- Money off, for people the organizer gives the code to. The discount comes
-- out of the organizer's share; Vera's fee is still worked out on the full
-- price, so a code never costs Vera anything.
CREATE TABLE promo_codes (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id       uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    -- The organizer's own label; never shown to buyers.
    name           text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 60),
    code           citext      NOT NULL CHECK (code ~ '^[A-Za-z0-9-]{3,24}$'),
    discount_type  text        NOT NULL CHECK (discount_type IN ('percent', 'fixed')),
    -- 1 to 100 for percent; kobo off each item for fixed.
    discount_value bigint      NOT NULL CHECK (discount_value > 0),
    applies_to     text        NOT NULL DEFAULT 'ticket' CHECK (applies_to IN ('ticket', 'addons')),
    -- 0 means no ceiling.
    max_uses       integer     NOT NULL DEFAULT 0 CHECK (max_uses >= 0),
    per_user_limit smallint    NOT NULL DEFAULT 1 CHECK (per_user_limit BETWEEN 1 AND 20),
    uses           integer     NOT NULL DEFAULT 0 CHECK (uses >= 0),
    ends_at        timestamptz,
    -- Listed on the event for anyone. Off by default: a code handed to a few
    -- people must never appear to everyone.
    is_public      boolean     NOT NULL DEFAULT false,
    active         boolean     NOT NULL DEFAULT true,
    created_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (event_id, code),
    CHECK (max_uses = 0 OR uses <= max_uses),
    CHECK (discount_type <> 'percent' OR discount_value <= 100)
);

ALTER TABLE orders
    ADD COLUMN kind               text   NOT NULL DEFAULT 'purchase' CHECK (kind IN ('purchase', 'upgrade')),
    -- An upgrade moves this ticket to the order's tier once paid.
    ADD COLUMN upgrade_ticket_id  uuid   REFERENCES tickets (id),
    ADD COLUMN promo_code_id      uuid   REFERENCES promo_codes (id),
    ADD COLUMN unit_discount_kobo bigint NOT NULL DEFAULT 0 CHECK (unit_discount_kobo >= 0),
    ADD COLUMN add_ons_kobo       bigint NOT NULL DEFAULT 0 CHECK (add_ons_kobo >= 0),
    -- Receipts are emailed by the worker, so checkout never waits on email.
    ADD COLUMN receipt_sent_at    timestamptz;

CREATE INDEX orders_receipt_due_idx ON orders (paid_at) WHERE status = 'paid' AND receipt_sent_at IS NULL;
CREATE INDEX orders_promo_idx ON orders (promo_code_id, buyer_id) WHERE promo_code_id IS NOT NULL;

ALTER TABLE tickets ADD COLUMN unit_discount_kobo bigint NOT NULL DEFAULT 0;

-- Add-ons bought with an order, priced and frozen like its tickets.
CREATE TABLE order_add_ons (
    order_id           uuid     NOT NULL REFERENCES orders (id),
    variant_id         uuid     NOT NULL REFERENCES add_on_variants (id),
    add_on_id          uuid     NOT NULL REFERENCES add_ons (id),
    quantity           smallint NOT NULL CHECK (quantity BETWEEN 1 AND 200),
    unit_base_kobo     bigint   NOT NULL,
    unit_fee_kobo      bigint   NOT NULL,
    unit_discount_kobo bigint   NOT NULL DEFAULT 0,
    unit_total_kobo    bigint   NOT NULL,
    -- How many have been handed over at the door or desk.
    redeemed           smallint NOT NULL DEFAULT 0 CHECK (redeemed BETWEEN 0 AND quantity),
    PRIMARY KEY (order_id, variant_id)
);

-- People waiting for a sold-out date. Told when seats come back.
CREATE TABLE waitlist_entries (
    date_id     uuid        NOT NULL REFERENCES event_occurrences (id) ON DELETE CASCADE,
    event_id    uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    user_id     uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    quantity    smallint    NOT NULL DEFAULT 1 CHECK (quantity BETWEEN 1 AND 10),
    created_at  timestamptz NOT NULL DEFAULT now(),
    notified_at timestamptz,
    PRIMARY KEY (date_id, user_id)
);

CREATE INDEX waitlist_waiting_idx ON waitlist_entries (date_id, created_at) WHERE notified_at IS NULL;

-- Gives back everything an unpaid order was holding: its seats, its add-on
-- stock and its use of a promo code. Called once, when an order stops being
-- pending without being paid (expired, cancelled, or refunded).
-- +goose StatementBegin
CREATE FUNCTION release_order_holds(target uuid) RETURNS void LANGUAGE sql AS $$
    UPDATE tier_sales ts SET held = greatest(ts.held - o.quantity, 0)
    FROM orders o WHERE o.id = target AND ts.occurrence_id = o.date_id AND ts.tier_id = o.tier_id;
    UPDATE add_on_sales s SET held = greatest(s.held - a.quantity, 0)
    FROM order_add_ons a JOIN orders o ON o.id = a.order_id
    WHERE a.order_id = target AND s.date_id = o.date_id AND s.variant_id = a.variant_id;
    UPDATE promo_codes p SET uses = greatest(p.uses - 1, 0)
    FROM orders o WHERE o.id = target AND p.id = o.promo_code_id;
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION release_order_holds(uuid);
DROP TABLE waitlist_entries;
DROP TABLE order_add_ons;
ALTER TABLE tickets DROP COLUMN unit_discount_kobo;
DROP INDEX orders_promo_idx;
DROP INDEX orders_receipt_due_idx;
ALTER TABLE orders DROP COLUMN receipt_sent_at, DROP COLUMN add_ons_kobo, DROP COLUMN unit_discount_kobo,
    DROP COLUMN promo_code_id, DROP COLUMN upgrade_ticket_id, DROP COLUMN kind;
DROP TABLE promo_codes;
DROP TABLE add_on_sales;
DROP TABLE add_on_variants;
DROP TABLE add_ons;
