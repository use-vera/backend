-- +goose Up

-- An event's own landing page, built from blocks on the web.
CREATE TABLE event_pages (
    event_id     uuid PRIMARY KEY REFERENCES events (id) ON DELETE CASCADE,
    -- The address it answers to now (vera.tickets/<slug>).
    slug         citext      NOT NULL UNIQUE,
    status       text        NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'published')),
    -- Checked block by block on the server before they are stored.
    theme        jsonb       NOT NULL DEFAULT '{}',
    blocks       jsonb       NOT NULL DEFAULT '[]',
    seo          jsonb       NOT NULL DEFAULT '{}',
    published_at timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);

-- Every address a page has ever answered to, current one included. Old
-- addresses keep working (posters outlive a rename), and nobody else can
-- take them: one primary key guards current and old alike.
CREATE TABLE event_page_slugs (
    slug       citext PRIMARY KEY CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(slug) BETWEEN 3 AND 60),
    event_id   uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX event_page_slugs_event_idx ON event_page_slugs (event_id);

-- One rating per person per event, from someone who went: date_id is the
-- date they attended. Editing it replaces it.
CREATE TABLE event_ratings (
    event_id   uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    date_id    uuid        REFERENCES event_occurrences (id) ON DELETE SET NULL,
    rating     smallint    NOT NULL CHECK (rating BETWEEN 1 AND 5),
    review     text        NOT NULL DEFAULT '' CHECK (char_length(review) <= 600),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (event_id, user_id)
);

CREATE INDEX event_ratings_recent_idx ON event_ratings (event_id, updated_at DESC, user_id);

-- Kept by a trigger, so the event page never averages rows.
ALTER TABLE events
    ADD COLUMN rating_count integer NOT NULL DEFAULT 0 CHECK (rating_count >= 0),
    ADD COLUMN rating_total integer NOT NULL DEFAULT 0 CHECK (rating_total >= 0);

-- +goose StatementBegin
CREATE FUNCTION event_ratings_keep_totals() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        UPDATE events SET rating_count = greatest(rating_count - 1, 0), rating_total = greatest(rating_total - OLD.rating, 0)
        WHERE id = OLD.event_id;
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        UPDATE events SET rating_count = rating_count + 1, rating_total = rating_total + NEW.rating
        WHERE id = NEW.event_id;
        RETURN NEW;
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER event_ratings_totals
    AFTER INSERT OR UPDATE OF rating OR DELETE ON event_ratings
    FOR EACH ROW EXECUTE FUNCTION event_ratings_keep_totals();

-- When someone wants reminding before each date of an event they hold a
-- ticket for. Sent by the notifications milestone.
CREATE TABLE event_reminders (
    event_id        uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    user_id         uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    enabled         boolean     NOT NULL DEFAULT true,
    -- Minutes before a date starts, largest first.
    offsets_minutes integer[]   NOT NULL DEFAULT '{1440,180,30}'
                        CHECK (cardinality(offsets_minutes) BETWEEN 1 AND 5),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (event_id, user_id)
);

-- +goose Down
DROP TABLE event_reminders;
DROP TRIGGER event_ratings_totals ON event_ratings;
DROP FUNCTION event_ratings_keep_totals();
ALTER TABLE events DROP COLUMN rating_total, DROP COLUMN rating_count;
DROP TABLE event_ratings;
DROP TABLE event_page_slugs;
DROP TABLE event_pages;
