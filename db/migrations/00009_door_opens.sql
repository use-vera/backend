-- +goose Up

-- How long before each date starts its door opens (and its tickets start
-- working). Set by the organizer; two hours unless they say otherwise.
ALTER TABLE events ADD COLUMN door_opens_minutes integer NOT NULL DEFAULT 120
    CHECK (door_opens_minutes BETWEEN 0 AND 1440);

-- +goose Down
ALTER TABLE events DROP COLUMN door_opens_minutes;
