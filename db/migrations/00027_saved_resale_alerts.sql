-- +goose Up

-- Saving an event watches it for resale: once its date is sold out, the
-- person hears when resale tickets go up, like the waitlist does. This is
-- when they last heard, so a listing is told once and at most hourly.
ALTER TABLE saved_events ADD COLUMN resale_told_at timestamptz;

-- +goose Down
ALTER TABLE saved_events DROP COLUMN resale_told_at;
