-- +goose Up

-- People who reached an event's page through its ad: one row a person a day.
-- visitor is an id the phone or browser makes up for itself, so someone
-- who isn't signed in counts once too; user_id joins it to what they buy.
-- Organizers only ever see how many.
CREATE TABLE ad_visits (
    booking_id uuid        NOT NULL REFERENCES featured_bookings (id) ON DELETE CASCADE,
    format     text        NOT NULL REFERENCES ad_formats (format),
    visitor    uuid        NOT NULL,
    day        date        NOT NULL,
    user_id    uuid        REFERENCES users (id) ON DELETE CASCADE,
    visited_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (booking_id, format, visitor, day)
);
CREATE INDEX ad_visits_user_idx ON ad_visits (user_id) WHERE user_id IS NOT NULL;
CREATE INDEX ad_visits_visitor_idx ON ad_visits (visitor) WHERE user_id IS NULL;

INSERT INTO ad_visits (booking_id, format, visitor, day, user_id, visited_at)
SELECT c.booking_id, b.formats[1], c.user_id, c.day, c.user_id, c.clicked_at
FROM ad_clicks c JOIN featured_bookings b ON b.id = c.booking_id;
DROP TABLE ad_clicks;

-- Purchases an ad can take credit for: made within a week of a visit
-- through it. The last ad they came through gets the sale, so two ads never
-- count the same one.
CREATE VIEW ad_sales AS
SELECT v.booking_id, v.format, o.id AS order_id, o.quantity, o.total_kobo, o.created_at
FROM ad_visits v
JOIN featured_bookings b ON b.id = v.booking_id
JOIN orders o ON o.buyer_id = v.user_id AND o.event_id = b.event_id AND o.status = 'paid' AND o.kind = 'purchase'
    AND o.created_at >= v.visited_at AND o.created_at < v.visited_at + interval '7 days'
WHERE NOT EXISTS (
    SELECT 1 FROM ad_visits w JOIN featured_bookings c ON c.id = w.booking_id
    WHERE w.user_id = v.user_id AND c.event_id = b.event_id AND w.visited_at <= o.created_at
      AND (w.visited_at, w.booking_id, w.format, w.visitor) > (v.visited_at, v.booking_id, v.format, v.visitor));

-- When its organizer was told it had started, and sent how it did.
ALTER TABLE featured_bookings ADD COLUMN started_told_at timestamptz, ADD COLUMN results_sent_at timestamptz;
UPDATE featured_bookings SET started_told_at = now() WHERE first_day <= (now() AT TIME ZONE 'Africa/Lagos')::date;
UPDATE featured_bookings SET results_sent_at = now() WHERE first_day + days <= (now() AT TIME ZONE 'Africa/Lagos')::date;

-- +goose Down
ALTER TABLE featured_bookings DROP COLUMN results_sent_at, DROP COLUMN started_told_at;
DROP VIEW ad_sales;
CREATE TABLE ad_clicks (
    booking_id uuid        NOT NULL REFERENCES featured_bookings (id) ON DELETE CASCADE,
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    day        date        NOT NULL,
    clicked_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (booking_id, user_id, day)
);
CREATE INDEX ad_clicks_user_idx ON ad_clicks (user_id);
INSERT INTO ad_clicks (booking_id, user_id, day, clicked_at)
SELECT booking_id, user_id, day, min(visited_at) FROM ad_visits WHERE user_id IS NOT NULL GROUP BY 1, 2, 3;
DROP TABLE ad_visits;
