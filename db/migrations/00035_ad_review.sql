-- +goose Up

-- What the banner alone cost, so it can be given back on its own when it was
-- bought with a featured place that did run.
ALTER TABLE featured_bookings
    ADD COLUMN banner_kobo  bigint NOT NULL DEFAULT 0 CHECK (banner_kobo >= 0 AND banner_kobo <= amount_kobo),
    -- A paid banner that never ran: turned down, or not looked at in time.
    -- due: waiting on Paystack. sent: Paystack has it.
    ADD COLUMN refund_state text CHECK (refund_state IN ('due', 'sent')),
    ADD COLUMN refund_kobo  bigint NOT NULL DEFAULT 0 CHECK (refund_kobo >= 0 AND refund_kobo <= amount_kobo);
UPDATE featured_bookings SET banner_kobo = amount_kobo WHERE formats = ARRAY['banner'];
CREATE INDEX featured_bookings_review_idx ON featured_bookings (first_day) WHERE review = 'waiting' AND status = 'paid';
CREATE INDEX featured_bookings_refund_idx ON featured_bookings (id) WHERE refund_state = 'due';

-- +goose Down
DROP INDEX featured_bookings_refund_idx;
DROP INDEX featured_bookings_review_idx;
ALTER TABLE featured_bookings DROP COLUMN refund_kobo, DROP COLUMN refund_state, DROP COLUMN banner_kobo;
