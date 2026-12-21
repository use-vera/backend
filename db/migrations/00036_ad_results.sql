-- +goose Up

-- Who opened a promoted event, by day, so a ticket they buy within a week can
-- be put down to it. Organizers only ever see how many. Signed-in people
-- only, and forgotten with their account.
CREATE TABLE ad_clicks (
    booking_id uuid        NOT NULL REFERENCES featured_bookings (id) ON DELETE CASCADE,
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    day        date        NOT NULL,
    clicked_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (booking_id, user_id, day)
);
CREATE INDEX ad_clicks_user_idx ON ad_clicks (user_id);

-- When its organizer was told a run is about to end, so they're told once.
ALTER TABLE featured_bookings ADD COLUMN ending_told_at timestamptz;

-- +goose Down
ALTER TABLE featured_bookings DROP COLUMN ending_told_at;
DROP TABLE ad_clicks;
