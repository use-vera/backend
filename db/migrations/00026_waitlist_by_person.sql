-- +goose Up
-- Listing someone's waitlists (GET /v2/me/waitlists).
CREATE INDEX waitlist_user_idx ON waitlist_entries (user_id);

-- +goose Down
DROP INDEX waitlist_user_idx;
