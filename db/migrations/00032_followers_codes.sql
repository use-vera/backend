-- +goose Up

-- Following a host means hearing when they publish. This is when an event's
-- followers were told, so taking it down and putting it back tells nobody
-- twice. Events already live count as told: only new ones are news.
ALTER TABLE events ADD COLUMN followers_told_at timestamptz;
UPDATE events SET followers_told_at = now() WHERE status = 'published';
CREATE INDEX events_followers_untold_idx ON events (published_at) WHERE status = 'published' AND followers_told_at IS NULL;

-- The push switch for it.
ALTER TABLE users ADD COLUMN push_hosts boolean NOT NULL DEFAULT true;
ALTER TABLE notifications DROP CONSTRAINT notifications_topic_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_topic_check
    CHECK (topic IN ('reminders', 'resale', 'event_chat', 'social', 'watches', 'hosts'));

-- The barcode version emailed to the holder an hour before the date. A ticket
-- that changes hands gets a new version, so its new holder is emailed too.
ALTER TABLE tickets ADD COLUMN code_emailed_version integer;

-- +goose Down
ALTER TABLE tickets DROP COLUMN code_emailed_version;
UPDATE notifications SET topic = NULL WHERE topic = 'hosts';
ALTER TABLE notifications DROP CONSTRAINT notifications_topic_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_topic_check
    CHECK (topic IN ('reminders', 'resale', 'event_chat', 'social', 'watches'));
ALTER TABLE users DROP COLUMN push_hosts;
DROP INDEX events_followers_untold_idx;
ALTER TABLE events DROP COLUMN followers_told_at;
