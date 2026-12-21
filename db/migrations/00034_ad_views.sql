-- +goose Up

-- How often each promoted event was seen and opened, by day (Lagos). Seen
-- counts decide who's shown first, so every place gets its share, and are
-- what organizers are told. Counts only: nothing about who looked.
CREATE TABLE ad_stats (
    day        date    NOT NULL,
    booking_id uuid    NOT NULL REFERENCES featured_bookings (id),
    format     text    NOT NULL REFERENCES ad_formats (format),
    views      integer NOT NULL DEFAULT 0 CHECK (views >= 0),
    clicks     integer NOT NULL DEFAULT 0 CHECK (clicks >= 0),
    PRIMARY KEY (day, booking_id, format)
);
CREATE INDEX ad_stats_booking_idx ON ad_stats (booking_id);

-- +goose Down
DROP TABLE ad_stats;
