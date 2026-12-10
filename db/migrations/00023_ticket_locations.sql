-- +goose Up

-- Where a ticket's holder last was, reported by their phone while the
-- ticket is open. Check-in uses a recent one to see they're at the venue;
-- with none, the venue check is skipped. Only the latest point is kept.
CREATE TABLE ticket_locations (
    ticket_id   uuid PRIMARY KEY REFERENCES tickets (id) ON DELETE CASCADE,
    latitude    double precision NOT NULL CHECK (latitude BETWEEN -90 AND 90),
    longitude   double precision NOT NULL CHECK (longitude BETWEEN -180 AND 180),
    accuracy_m  integer          NOT NULL CHECK (accuracy_m BETWEEN 0 AND 5000),
    location    geography(Point, 4326) GENERATED ALWAYS AS
                    (ST_SetSRID(ST_MakePoint(longitude, latitude), 4326)::geography) STORED,
    reported_at timestamptz      NOT NULL DEFAULT now()
);
CREATE INDEX ticket_locations_reported_idx ON ticket_locations (reported_at);

-- +goose Down
DROP TABLE ticket_locations;
