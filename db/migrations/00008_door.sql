-- +goose Up

-- Bumped whenever a ticket changes hands, so a barcode screenshot kept by
-- the previous holder stops working at the door.
ALTER TABLE tickets
    ADD COLUMN barcode_version integer     NOT NULL DEFAULT 1,
    -- When the ticket last changed, for door phones syncing their list.
    ADD COLUMN updated_at      timestamptz NOT NULL DEFAULT now(),
    -- Which door phone scanned it, when it was scanned offline.
    ADD COLUMN used_device_id  uuid;

CREATE INDEX tickets_door_sync_idx ON tickets (date_id, updated_at);

-- +goose StatementBegin
CREATE FUNCTION tickets_touch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tickets_touch BEFORE UPDATE ON tickets FOR EACH ROW EXECUTE FUNCTION tickets_touch();

-- Phones registered to scan an event's tickets. Revoking one stops it at
-- once, including scans it uploads later.
CREATE TABLE check_in_devices (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id     uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    user_id      uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name         text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 60),
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    revoked_at   timestamptz
);

CREATE INDEX check_in_devices_event_idx ON check_in_devices (event_id, created_at);

-- Every scan a door phone uploads, whatever happened to it. The phone's own
-- id for the scan makes uploading the same batch twice harmless.
CREATE TABLE check_in_scans (
    device_id      uuid        NOT NULL REFERENCES check_in_devices (id) ON DELETE CASCADE,
    client_scan_id text        NOT NULL CHECK (char_length(client_scan_id) BETWEEN 1 AND 64),
    ticket_id      uuid        REFERENCES tickets (id) ON DELETE CASCADE,
    date_id        uuid        NOT NULL REFERENCES event_occurrences (id) ON DELETE CASCADE,
    scanned_at     timestamptz NOT NULL,
    -- admitted: this scan checked the ticket in. duplicate: the ticket was
    -- already in (by another door, or earlier). rejected: not good for this
    -- door (wrong date, old barcode, refunded, outside its window).
    outcome        text        NOT NULL CHECK (outcome IN ('admitted', 'duplicate', 'rejected')),
    reason         text        NOT NULL DEFAULT '',
    received_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (device_id, client_scan_id)
);

CREATE INDEX check_in_scans_conflicts_idx ON check_in_scans (date_id, received_at) WHERE outcome <> 'admitted';

-- Sending a ticket to someone. It stays the sender's until accepted.
CREATE TABLE ticket_transfers (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ticket_id    uuid        NOT NULL REFERENCES tickets (id) ON DELETE CASCADE,
    from_user_id uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    to_user_id   uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    status       text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'accepted', 'declined', 'cancelled')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    responded_at timestamptz,
    CHECK (from_user_id <> to_user_id)
);

-- One open offer per ticket at a time.
CREATE UNIQUE INDEX ticket_transfers_open_idx ON ticket_transfers (ticket_id) WHERE status = 'pending';
CREATE INDEX ticket_transfers_incoming_idx ON ticket_transfers (to_user_id, created_at DESC) WHERE status = 'pending';

-- Money going back to a buyer: from a cancelled event or date, or a payment
-- that couldn't become tickets. The worker sends each to Paystack, retrying
-- until Paystack accepts it.
CREATE TABLE refunds (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id          uuid        NOT NULL UNIQUE REFERENCES orders (id),
    amount_kobo       bigint      NOT NULL CHECK (amount_kobo > 0),
    reason            text        NOT NULL,
    -- queued: waiting to send. submitted: Paystack accepted it. failed:
    -- gave up after retries; needs a person.
    status            text        NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'submitted', 'failed')),
    attempts          integer     NOT NULL DEFAULT 0,
    last_error        text        NOT NULL DEFAULT '',
    next_attempt_at   timestamptz NOT NULL DEFAULT now(),
    submitted_at      timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX refunds_due_idx ON refunds (next_attempt_at) WHERE status = 'queued';

ALTER TABLE orders DROP CONSTRAINT orders_status_check;
ALTER TABLE orders ADD CONSTRAINT orders_status_check
    CHECK (status IN ('pending', 'paid', 'expired', 'cancelled', 'refund_due', 'refunded'));

-- Messages to an event's ticket holders: changes the organizer made, and
-- announcements they wrote. The worker emails them (chat and push join in
-- the social milestone). Edits made close together go out as one message.
CREATE TABLE event_updates (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id   uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    -- Only these dates' ticket holders hear it; null means every future date.
    date_id    uuid        REFERENCES event_occurrences (id) ON DELETE CASCADE,
    kind       text        NOT NULL CHECK (kind IN ('changed', 'announcement', 'cancelled')),
    message    text        NOT NULL CHECK (char_length(message) BETWEEN 1 AND 2000),
    author_id  uuid        REFERENCES users (id),
    created_at timestamptz NOT NULL DEFAULT now(),
    sent_at    timestamptz
);

CREATE INDEX event_updates_unsent_idx ON event_updates (created_at) WHERE sent_at IS NULL;

-- +goose Down
DROP TABLE event_updates;
ALTER TABLE orders DROP CONSTRAINT orders_status_check;
-- Without the refunds table, a refunded order is back to owing a refund.
UPDATE orders SET status = 'refund_due' WHERE status = 'refunded';
ALTER TABLE orders ADD CONSTRAINT orders_status_check
    CHECK (status IN ('pending', 'paid', 'expired', 'cancelled', 'refund_due'));
DROP TABLE refunds;
DROP TABLE ticket_transfers;
DROP TABLE check_in_scans;
DROP TABLE check_in_devices;
DROP TRIGGER tickets_touch ON tickets;
DROP FUNCTION tickets_touch();
DROP INDEX tickets_door_sync_idx;
ALTER TABLE tickets DROP COLUMN used_device_id, DROP COLUMN updated_at, DROP COLUMN barcode_version;
