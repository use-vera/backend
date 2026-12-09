-- +goose Up

-- The inbox. Every notification lands here; a push is sent as well unless
-- the person has turned off that topic. Title and body are written when the
-- notification is made, so the inbox reads in one query.
CREATE TABLE notifications (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind       text        NOT NULL CHECK (char_length(kind) BETWEEN 1 AND 60),
    -- Which push switch on the user row decides the push; null means the
    -- push always goes (money, tickets, safety).
    topic      text        CHECK (topic IN ('reminders', 'resale', 'event_chat', 'social', 'watches')),
    title      text        NOT NULL CHECK (char_length(title) BETWEEN 1 AND 120),
    body       text        NOT NULL CHECK (char_length(body) BETWEEN 1 AND 400),
    -- Where tapping it goes: ids only, never personal data.
    data       jsonb       NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(data) = 'object'),
    actor_id   uuid        REFERENCES users (id) ON DELETE SET NULL,
    event_id   uuid        REFERENCES events (id) ON DELETE CASCADE,
    -- Set by senders that may run twice (timers, retries), so the second run
    -- adds nothing.
    dedupe_key text        CHECK (char_length(dedupe_key) <= 200),
    created_at timestamptz NOT NULL DEFAULT now(),
    read_at    timestamptz
);

CREATE UNIQUE INDEX notifications_dedupe_idx ON notifications (user_id, dedupe_key) WHERE dedupe_key IS NOT NULL;
CREATE INDEX notifications_inbox_idx ON notifications (user_id, created_at DESC, id DESC);
CREATE INDEX notifications_unread_idx ON notifications (user_id) WHERE read_at IS NULL;
-- Deleting an account removes notifications about the person too.
CREATE INDEX notifications_actor_idx ON notifications (actor_id) WHERE actor_id IS NOT NULL;
-- Old notifications are deleted by the worker.
CREATE INDEX notifications_created_idx ON notifications (created_at);

-- +goose Down
DROP TABLE notifications;
