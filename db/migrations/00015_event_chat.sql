-- +goose Up

-- An event's chat is a conversation too, so messages, edits, unsending
-- and paging work the same everywhere. Its members aren't stored: whoever
-- holds a ticket, runs the door or hosts may read and write.
ALTER TABLE conversations DROP CONSTRAINT conversations_kind_check;
ALTER TABLE conversations ADD CONSTRAINT conversations_kind_check CHECK (kind IN ('direct', 'group', 'event'));
ALTER TABLE conversations ADD COLUMN event_id uuid UNIQUE REFERENCES events (id) ON DELETE CASCADE;
ALTER TABLE conversations ADD CONSTRAINT conversations_event_check CHECK ((kind = 'event') = (event_id IS NOT NULL));

-- Who a message called out, so their names show highlighted. Only people
-- who can read the chat are kept.
ALTER TABLE messages
    ADD COLUMN mentions          uuid[]  NOT NULL DEFAULT '{}' CHECK (cardinality(mentions) <= 50),
    ADD COLUMN mentions_everyone boolean NOT NULL DEFAULT false;

-- Who can read an event's chat is worked out from its tickets on every
-- send, mention and @ search.
CREATE INDEX tickets_event_holder_idx ON tickets (event_id, holder_id) WHERE status IN ('valid', 'used');

-- +goose Down
DROP INDEX tickets_event_holder_idx;
ALTER TABLE messages DROP COLUMN mentions_everyone, DROP COLUMN mentions;
ALTER TABLE conversations DROP CONSTRAINT conversations_event_check;
DELETE FROM conversations WHERE kind = 'event';
ALTER TABLE conversations DROP COLUMN event_id;
ALTER TABLE conversations DROP CONSTRAINT conversations_kind_check;
ALTER TABLE conversations ADD CONSTRAINT conversations_kind_check CHECK (kind IN ('direct', 'group'));
