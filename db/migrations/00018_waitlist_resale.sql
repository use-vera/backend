-- +goose Up

-- The waitlist doubles as a resale watch: people waiting on a sold-out date
-- also hear when someone puts a ticket for it up for resale. This is when
-- they were last told, so each new listing is news once and a busy market
-- can't buzz them more than once an hour.
ALTER TABLE waitlist_entries ADD COLUMN resale_told_at timestamptz;

-- Finding listings for a date that went up since someone was last told.
CREATE INDEX resale_listings_date_new_idx ON resale_listings (date_id, created_at) WHERE status = 'listed';

-- +goose Down
DROP INDEX resale_listings_date_new_idx;
ALTER TABLE waitlist_entries DROP COLUMN resale_told_at;
