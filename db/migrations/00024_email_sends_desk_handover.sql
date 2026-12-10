-- +goose Up

-- A ticket can be offered to an email address with no Vera account yet.
-- The offer waits on the address; whoever signs in with it (proving they
-- own it with a sign-in code) sees it and can accept. Exactly one of the
-- two is set.
ALTER TABLE ticket_transfers ALTER COLUMN to_user_id DROP NOT NULL;
ALTER TABLE ticket_transfers ADD COLUMN to_email citext;
ALTER TABLE ticket_transfers ADD CONSTRAINT ticket_transfers_one_recipient
    CHECK ((to_user_id IS NULL) <> (to_email IS NULL));
ALTER TABLE ticket_transfers DROP CONSTRAINT ticket_transfers_check;
ALTER TABLE ticket_transfers ADD CONSTRAINT ticket_transfers_not_to_self
    CHECK (to_user_id IS NULL OR from_user_id <> to_user_id);
CREATE INDEX ticket_transfers_email_idx ON ticket_transfers (to_email) WHERE status = 'pending' AND to_email IS NOT NULL;

-- Extras handed over at a desk: who did it and when, for the organizer's
-- records. The count stays on order_add_ons.redeemed.
ALTER TABLE order_add_ons ADD COLUMN last_redeemed_at timestamptz, ADD COLUMN last_redeemed_by uuid REFERENCES users (id);

-- +goose Down
ALTER TABLE order_add_ons DROP COLUMN last_redeemed_by, DROP COLUMN last_redeemed_at;
DROP INDEX ticket_transfers_email_idx;
DELETE FROM ticket_transfers WHERE to_user_id IS NULL;
ALTER TABLE ticket_transfers DROP CONSTRAINT ticket_transfers_not_to_self;
ALTER TABLE ticket_transfers ADD CONSTRAINT ticket_transfers_check CHECK (from_user_id <> to_user_id);
ALTER TABLE ticket_transfers DROP CONSTRAINT ticket_transfers_one_recipient;
ALTER TABLE ticket_transfers DROP COLUMN to_email;
ALTER TABLE ticket_transfers ALTER COLUMN to_user_id SET NOT NULL;
