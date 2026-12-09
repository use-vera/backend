-- +goose Up

-- Some notifications only exist to push: a new message lights up the
-- phone, but the conversation list (not the inbox) is where it's read.
ALTER TABLE notifications ADD COLUMN in_inbox boolean NOT NULL DEFAULT true;
DROP INDEX notifications_inbox_idx;
DROP INDEX notifications_unread_idx;
CREATE INDEX notifications_inbox_idx ON notifications (user_id, created_at DESC, id DESC) WHERE in_inbox;
CREATE INDEX notifications_unread_idx ON notifications (user_id) WHERE read_at IS NULL AND in_inbox;

-- A conversation: two people (direct), or a Together group's chat.
CREATE TABLE conversations (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind            text        NOT NULL CHECK (kind IN ('direct', 'group')),
    -- The two people's ids, sorted and joined: one direct conversation per pair.
    direct_key      text        UNIQUE,
    title           text        CHECK (char_length(title) BETWEEN 1 AND 80),
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    last_message_id uuid,
    CHECK ((kind = 'direct') = (direct_key IS NOT NULL))
);

-- Who is in it, and where each of them is up to. The last message time is
-- kept here too, so someone's conversation list is one index scan.
CREATE TABLE conversation_members (
    conversation_id uuid        NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    user_id         uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    joined_at       timestamptz NOT NULL DEFAULT now(),
    left_at         timestamptz,
    -- Ordering for the list: the last message, or joining if nothing yet.
    sort_at         timestamptz NOT NULL DEFAULT now(),
    last_read_at    timestamptz,
    unread_count    integer     NOT NULL DEFAULT 0 CHECK (unread_count >= 0),
    -- Muted: no pushes, still counted as unread.
    muted           boolean     NOT NULL DEFAULT false,
    PRIMARY KEY (conversation_id, user_id)
);

CREATE INDEX conversation_members_list_idx ON conversation_members (user_id, sort_at DESC, conversation_id DESC) WHERE left_at IS NULL;

CREATE TABLE messages (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    conversation_id uuid        NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    sender_id       uuid        REFERENCES users (id) ON DELETE SET NULL,
    -- Empty once unsent.
    body            text        NOT NULL CHECK (char_length(body) <= 2000),
    -- An event shared as a card.
    event_id        uuid        REFERENCES events (id) ON DELETE SET NULL,
    reply_to_id     uuid        REFERENCES messages (id) ON DELETE SET NULL,
    -- Chosen by the sending app, so a retried send doesn't post twice.
    client_id       text        CHECK (char_length(client_id) BETWEEN 1 AND 64),
    created_at      timestamptz NOT NULL DEFAULT now(),
    edited_at       timestamptz,
    deleted_at      timestamptz,
    CHECK (deleted_at IS NOT NULL OR char_length(body) >= 1 OR event_id IS NOT NULL)
);

CREATE INDEX messages_conversation_idx ON messages (conversation_id, created_at DESC, id DESC);
CREATE UNIQUE INDEX messages_client_idx ON messages (sender_id, client_id) WHERE client_id IS NOT NULL;
-- Deleting an account unsends what the person wrote.
CREATE INDEX messages_sender_idx ON messages (sender_id) WHERE deleted_at IS NULL;

ALTER TABLE conversations ADD CONSTRAINT conversations_last_message_fk
    FOREIGN KEY (last_message_id) REFERENCES messages (id) ON DELETE SET NULL;

-- +goose Down
ALTER TABLE conversations DROP CONSTRAINT conversations_last_message_fk;
DROP TABLE messages;
DROP TABLE conversation_members;
DROP TABLE conversations;
DROP INDEX notifications_unread_idx;
DROP INDEX notifications_inbox_idx;
ALTER TABLE notifications DROP COLUMN in_inbox;
CREATE INDEX notifications_inbox_idx ON notifications (user_id, created_at DESC, id DESC);
CREATE INDEX notifications_unread_idx ON notifications (user_id) WHERE read_at IS NULL;
