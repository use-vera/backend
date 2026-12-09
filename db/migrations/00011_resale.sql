-- +goose Up

-- How an organizer lets their tickets be resold.
ALTER TABLE events
    ADD COLUMN resale_enabled          boolean NOT NULL DEFAULT true,
    ADD COLUMN resale_allow_bids       boolean NOT NULL DEFAULT true,
    -- A resale price can be at most this much above what the seller paid.
    ADD COLUMN resale_max_markup_pct   integer NOT NULL DEFAULT 25 CHECK (resale_max_markup_pct BETWEEN 0 AND 100),
    -- How long a bidder has to pay once the seller accepts their bid.
    ADD COLUMN resale_bid_window_hours integer NOT NULL DEFAULT 12 CHECK (resale_bid_window_hours BETWEEN 1 AND 72);

-- A ticket up for resale. The ticket stays the seller's (and keeps working)
-- until someone pays; then it moves to them with a new barcode.
CREATE TABLE resale_listings (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ticket_id      uuid        NOT NULL REFERENCES tickets (id),
    seller_id      uuid        NOT NULL REFERENCES users (id),
    event_id       uuid        NOT NULL REFERENCES events (id),
    date_id        uuid        NOT NULL REFERENCES event_occurrences (id),
    tier_id        uuid        NOT NULL REFERENCES ticket_tiers (id),
    -- The seller's asking price; what they receive.
    price_kobo     bigint      NOT NULL CHECK (price_kobo > 0),
    -- listed: anyone can buy. sold: done. cancelled: taken down (by the
    -- seller, or because the ticket was used, sent or called off).
    status         text        NOT NULL DEFAULT 'listed' CHECK (status IN ('listed', 'sold', 'cancelled')),
    -- A bid the seller accepted: only that bidder can buy, at their price,
    -- until the reservation runs out.
    reserved_bid_id uuid,
    reserved_until timestamptz,
    -- The checkout paying for it right now, until its hold runs out.
    held_by_order  uuid,
    held_until     timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    sold_at        timestamptz
);
-- One live listing per ticket.
CREATE UNIQUE INDEX resale_listings_live_idx ON resale_listings (ticket_id) WHERE status = 'listed';
CREATE INDEX resale_listings_market_idx ON resale_listings (event_id, date_id, price_kobo) WHERE status = 'listed';
CREATE INDEX resale_listings_seller_idx ON resale_listings (seller_id, created_at DESC);

CREATE TABLE resale_bids (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    listing_id  uuid        NOT NULL REFERENCES resale_listings (id),
    bidder_id   uuid        NOT NULL REFERENCES users (id),
    amount_kobo bigint      NOT NULL CHECK (amount_kobo > 0),
    -- open: waiting on the seller. accepted: the bidder can buy at this
    -- price. paid: they did. rejected / withdrawn / lapsed: over.
    status      text        NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'accepted', 'paid', 'rejected', 'withdrawn', 'lapsed')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);
-- One live bid per person per listing.
CREATE UNIQUE INDEX resale_bids_live_idx ON resale_bids (listing_id, bidder_id) WHERE status IN ('open', 'accepted');
CREATE INDEX resale_bids_bidder_idx ON resale_bids (bidder_id, created_at DESC);

ALTER TABLE resale_listings ADD CONSTRAINT resale_listings_reserved_bid_fk FOREIGN KEY (reserved_bid_id) REFERENCES resale_bids (id);

-- A resale is an order too: the buyer pays the seller's price plus Vera's fee.
ALTER TABLE orders DROP CONSTRAINT orders_kind_check;
ALTER TABLE orders ADD CONSTRAINT orders_kind_check CHECK (kind IN ('purchase', 'upgrade', 'resale'));
ALTER TABLE orders ADD COLUMN listing_id uuid REFERENCES resale_listings (id);
CREATE INDEX orders_listing_idx ON orders (listing_id) WHERE listing_id IS NOT NULL;

ALTER TABLE ledger_entries ADD COLUMN listing_id uuid REFERENCES resale_listings (id);
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'resale', 'fee', 'processor_fee',
    'settlement', 'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned'));

-- A ticket that gets used stops being for sale, without check-in (one
-- statement, kept fast) having to know about resale.
-- +goose StatementBegin
CREATE FUNCTION resale_stops_when_used() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE resale_listings SET status = 'cancelled', updated_at = now()
    WHERE ticket_id = NEW.id AND status = 'listed';
    UPDATE resale_bids b SET status = 'lapsed', updated_at = now()
    FROM resale_listings l
    WHERE b.listing_id = l.id AND l.ticket_id = NEW.id AND b.status IN ('open', 'accepted');
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER tickets_resale_stops AFTER UPDATE OF status ON tickets
    FOR EACH ROW WHEN (OLD.status = 'valid' AND NEW.status <> 'valid')
    EXECUTE FUNCTION resale_stops_when_used();

-- Letting go of a checkout: a resale checkout holds the listing, not seats.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION release_order_holds(target uuid) RETURNS void LANGUAGE sql AS $$
    UPDATE tier_sales ts SET held = greatest(ts.held - o.quantity, 0)
    FROM orders o WHERE o.id = target AND o.kind <> 'resale' AND ts.occurrence_id = o.date_id AND ts.tier_id = o.tier_id;
    UPDATE add_on_sales s SET held = greatest(s.held - a.quantity, 0)
    FROM order_add_ons a JOIN orders o ON o.id = a.order_id
    WHERE a.order_id = target AND s.date_id = o.date_id AND s.variant_id = a.variant_id;
    UPDATE promo_codes p SET uses = greatest(p.uses - 1, 0)
    FROM orders o WHERE o.id = target AND p.id = o.promo_code_id;
    UPDATE resale_listings SET held_by_order = NULL, held_until = NULL WHERE held_by_order = target;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION release_order_holds(target uuid) RETURNS void LANGUAGE sql AS $$
    UPDATE tier_sales ts SET held = greatest(ts.held - o.quantity, 0)
    FROM orders o WHERE o.id = target AND ts.occurrence_id = o.date_id AND ts.tier_id = o.tier_id;
    UPDATE add_on_sales s SET held = greatest(s.held - a.quantity, 0)
    FROM order_add_ons a JOIN orders o ON o.id = a.order_id
    WHERE a.order_id = target AND s.date_id = o.date_id AND s.variant_id = a.variant_id;
    UPDATE promo_codes p SET uses = greatest(p.uses - 1, 0)
    FROM orders o WHERE o.id = target AND p.id = o.promo_code_id;
$$;
-- +goose StatementEnd
-- Ledger rows are never deleted, so rolling back after a resale has been
-- recorded fails on purpose (the kind check below won't accept them).
DROP TRIGGER tickets_resale_stops ON tickets;
DROP FUNCTION resale_stops_when_used();
ALTER TABLE ledger_entries DROP CONSTRAINT ledger_entries_kind_check;
ALTER TABLE ledger_entries ADD CONSTRAINT ledger_entries_kind_check CHECK (kind IN ('sale', 'fee', 'processor_fee', 'settlement',
    'refund', 'cancellation_cost', 'withdrawal', 'payout', 'payout_fee', 'withdrawal_returned'));
ALTER TABLE ledger_entries DROP COLUMN listing_id;
DROP INDEX orders_listing_idx;
ALTER TABLE orders DROP COLUMN listing_id;
ALTER TABLE orders DROP CONSTRAINT orders_kind_check;
ALTER TABLE orders ADD CONSTRAINT orders_kind_check CHECK (kind IN ('purchase', 'upgrade'));
ALTER TABLE resale_listings DROP CONSTRAINT resale_listings_reserved_bid_fk;
DROP TABLE resale_bids;
DROP TABLE resale_listings;
ALTER TABLE events DROP COLUMN resale_bid_window_hours, DROP COLUMN resale_max_markup_pct,
    DROP COLUMN resale_allow_bids, DROP COLUMN resale_enabled;
