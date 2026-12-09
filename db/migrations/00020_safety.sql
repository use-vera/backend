-- +goose Up

-- Emergency reporting, per event. People checked in at a date can report
-- what they see; reports add up to a confidence score, and past the
-- threshold everyone checked in is alerted (unless the host turned
-- automatic alerts off: then the host and door staff send it).
ALTER TABLE events
    ADD COLUMN emergency_reports     boolean  NOT NULL DEFAULT true,
    ADD COLUMN emergency_auto_alerts boolean  NOT NULL DEFAULT true,
    ADD COLUMN emergency_threshold   smallint NOT NULL DEFAULT 70 CHECK (emergency_threshold BETWEEN 40 AND 100);

-- One suspected emergency at one date. At most one is open per date; a
-- report while one is open joins it. Safety records: never deleted.
CREATE TABLE emergencies (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id         uuid             NOT NULL REFERENCES events (id),
    date_id          uuid             NOT NULL REFERENCES event_occurrences (id),
    category         text             NOT NULL CHECK (category IN
                         ('fire', 'medical', 'security_threat', 'structural_collapse', 'crowd_crush', 'violence', 'weather', 'other')),
    -- monitoring: reports coming in. detected: past half the threshold,
    -- shown to the host and staff. alerted: the crowd was told. resolved:
    -- the host or staff closed it (or the date ended).
    status           text             NOT NULL DEFAULT 'monitoring'
                         CHECK (status IN ('monitoring', 'detected', 'alerted', 'resolved')),
    confidence       smallint         NOT NULL DEFAULT 0 CHECK (confidence BETWEEN 0 AND 100),
    report_count     integer          NOT NULL DEFAULT 0,
    reports_per_min  real             NOT NULL DEFAULT 0,
    centroid_lat     double precision,
    centroid_lng     double precision,
    detected_at      timestamptz,
    alerted_at       timestamptz,
    resolved_at      timestamptz,
    resolved_by      uuid             REFERENCES users (id),
    false_alarm      boolean          NOT NULL DEFAULT false,
    resolution_note  text             NOT NULL DEFAULT '' CHECK (char_length(resolution_note) <= 500),
    created_at       timestamptz      NOT NULL DEFAULT now(),
    updated_at       timestamptz      NOT NULL DEFAULT now(),
    CHECK ((status = 'resolved') = (resolved_at IS NOT NULL))
);

CREATE UNIQUE INDEX emergencies_open_idx ON emergencies (date_id) WHERE status <> 'resolved';
CREATE INDEX emergencies_event_idx ON emergencies (event_id, created_at DESC);
-- The worker re-scores open emergencies as their reports age.
CREATE INDEX emergencies_active_idx ON emergencies (updated_at) WHERE status <> 'resolved';

-- One person's report on an emergency. Reporting again updates it:
-- created_at stays (a burst of new reports is a signal; one person
-- re-sending isn't), updated_at moves (a renewed report counts fully again).
CREATE TABLE emergency_reports (
    emergency_id uuid             NOT NULL REFERENCES emergencies (id),
    user_id      uuid             NOT NULL REFERENCES users (id),
    ticket_id    uuid             NOT NULL REFERENCES tickets (id),
    category     text             NOT NULL,
    description  text             NOT NULL DEFAULT '' CHECK (char_length(description) <= 500),
    latitude     double precision NOT NULL CHECK (latitude BETWEEN -90 AND 90),
    longitude    double precision NOT NULL CHECK (longitude BETWEEN -180 AND 180),
    accuracy_m   real             NOT NULL CHECK (accuracy_m >= 0),
    created_at   timestamptz      NOT NULL DEFAULT now(),
    updated_at   timestamptz      NOT NULL DEFAULT now(),
    PRIMARY KEY (emergency_id, user_id)
);

-- What the crowd was told: the automatic alert and any updates the host or
-- staff send; the title comes from the emergency when it's sent. A job
-- sends each straight after it's written; sent_at marks it done, so a retry
-- never alerts twice.
CREATE TABLE emergency_broadcasts (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    emergency_id    uuid        NOT NULL REFERENCES emergencies (id),
    kind            text        NOT NULL CHECK (kind IN ('alert', 'update')),
    body            text        NOT NULL CHECK (char_length(body) BETWEEN 1 AND 500),
    sent_by         uuid        REFERENCES users (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    sent_at         timestamptz,
    recipient_count integer
);

CREATE INDEX emergency_broadcasts_emergency_idx ON emergency_broadcasts (emergency_id, created_at);
CREATE INDEX emergency_broadcasts_unsent_idx ON emergency_broadcasts (created_at) WHERE sent_at IS NULL;

-- +goose Down
DROP TABLE emergency_broadcasts;
DROP TABLE emergency_reports;
DROP TABLE emergencies;
ALTER TABLE events DROP COLUMN emergency_threshold, DROP COLUMN emergency_auto_alerts, DROP COLUMN emergency_reports;
