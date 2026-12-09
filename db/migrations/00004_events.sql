-- +goose Up

-- Discovery categories (Music, Comedy, ...). Never deleted, only hidden,
-- because events and people's picks point at them by slug.
CREATE TABLE categories (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    slug        text        NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9][a-z0-9-]{0,47}$'),
    name        text        NOT NULL CHECK (char_length(name) BETWEEN 2 AND 60),
    icon_key    text        NOT NULL CHECK (icon_key IN ('music', 'sports', 'comedy', 'business', 'nightlife', 'arts',
                                'food', 'film', 'education', 'health', 'community', 'tech', 'fashion', 'other')),
    description text        NOT NULL DEFAULT '' CHECK (char_length(description) <= 200),
    sort_order  integer     NOT NULL DEFAULT 0,
    is_active   boolean     NOT NULL DEFAULT true,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

INSERT INTO categories (slug, name, icon_key, description, sort_order) VALUES
    ('music', 'Music', 'music', 'Concerts, gigs and festivals', 10),
    ('nightlife', 'Nightlife', 'nightlife', 'Parties, clubs and late nights', 20),
    ('comedy', 'Comedy', 'comedy', 'Stand-up, improv and comedy nights', 30),
    ('food', 'Food & Drink', 'food', 'Tastings, pop-ups and food festivals', 40),
    ('arts-culture', 'Arts & Culture', 'arts', 'Exhibitions, theatre, and creative showcases', 50),
    ('film', 'Film', 'film', 'Screenings, premieres, and film festivals', 60),
    ('sports', 'Sports', 'sports', 'Matches, races and watch parties', 70),
    ('tech', 'Tech', 'tech', 'Meetups, hackathons and demo days', 80),
    ('business', 'Business', 'business', 'Conferences, networking, and corporate events', 90),
    ('education', 'Education', 'education', 'Workshops, classes, and learning sessions', 100),
    ('health-wellness', 'Health & Wellness', 'health', 'Fitness, yoga, and wellness gatherings', 110),
    ('community', 'Community', 'community', 'Social hangouts, celebrations, and meetups', 120),
    ('fashion', 'Fashion', 'fashion', 'Runway shows, pop-ups, and style events', 130),
    ('other', 'Other', 'other', 'Everything else', 140);

-- A place events happen. Shared by every event held there, so a venue
-- builds a record (and later a verified badge) of its own.
CREATE TABLE venues (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name            text             NOT NULL CHECK (char_length(name) BETWEEN 2 AND 300),
    -- Lowercased, single-spaced: how two spellings of one place are matched.
    normalized_name text             NOT NULL,
    latitude        double precision NOT NULL CHECK (latitude BETWEEN -90 AND 90),
    longitude       double precision NOT NULL CHECK (longitude BETWEEN -180 AND 180),
    location        geography(Point, 4326) GENERATED ALWAYS AS
                        (ST_SetSRID(ST_MakePoint(longitude, latitude), 4326)::geography) STORED,
    verified        boolean          NOT NULL DEFAULT false,
    created_at      timestamptz      NOT NULL DEFAULT now()
);

CREATE INDEX venues_location_idx ON venues USING gist (location);
CREATE INDEX venues_name_trgm_idx ON venues USING gin (normalized_name gin_trgm_ops);

CREATE TABLE events (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organizer_id         uuid             NOT NULL REFERENCES users (id),
    venue_id             uuid             REFERENCES venues (id),
    status               text             NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'published', 'cancelled')),
    name                 text             NOT NULL CHECK (char_length(name) BETWEEN 2 AND 140),
    description          text             NOT NULL DEFAULT '' CHECK (char_length(description) <= 5000),
    image_url            text             NOT NULL DEFAULT '',
    address              text             NOT NULL CHECK (char_length(address) BETWEEN 2 AND 300),
    city                 text             NOT NULL DEFAULT '' CHECK (char_length(city) <= 80),
    -- Worked out on the server from the coordinates, never taken from the client.
    country              text             NOT NULL DEFAULT 'Other',
    latitude             double precision NOT NULL CHECK (latitude BETWEEN -90 AND 90),
    longitude            double precision NOT NULL CHECK (longitude BETWEEN -180 AND 180),
    location             geography(Point, 4326) GENERATED ALWAYS AS
                             (ST_SetSRID(ST_MakePoint(longitude, latitude), 4326)::geography) STORED,
    -- How close counts as "at the event" for check-in and safety reports.
    geofence_radius_m    integer          NOT NULL DEFAULT 150 CHECK (geofence_radius_m BETWEEN 20 AND 10000),
    -- The first date's start and end. For a series these are the template:
    -- every date runs at the same local times in the event's own zone.
    starts_at            timestamptz      NOT NULL,
    ends_at              timestamptz      NOT NULL,
    -- How the event repeats. 'none' is a one-off with a single date.
    recurrence           text             NOT NULL DEFAULT 'none'
                             CHECK (recurrence IN ('none', 'weekly', 'monthly_day', 'monthly_weekday')),
    recurrence_interval  smallint         NOT NULL DEFAULT 1 CHECK (recurrence_interval BETWEEN 1 AND 12),
    -- Weekly: the days it runs, 0 = Sunday.
    recurrence_days      smallint[]       NOT NULL DEFAULT '{}',
    -- Monthly by date: the day of the month (clamped to short months).
    recurrence_day_of_month smallint      CHECK (recurrence_day_of_month BETWEEN 1 AND 31),
    -- Monthly by weekday: the nth (1-4, or -1 for last) weekday of the month.
    recurrence_week_of_month smallint     CHECK (recurrence_week_of_month IN (1, 2, 3, 4, -1)),
    recurrence_weekday   smallint         CHECK (recurrence_weekday BETWEEN 0 AND 6),
    -- The last day a date can fall on, in the event's zone. Null runs on.
    recurrence_until     date,
    -- Dates are stored ahead up to here; a daily job extends open series.
    occurrences_through  timestamptz,
    -- When the last stored date ends. Whether the event is still on.
    series_ends_at       timestamptz      NOT NULL,
    -- Each event keeps its own zone, so times show right wherever it is.
    timezone             text             NOT NULL DEFAULT 'Africa/Lagos',
    currency             text             NOT NULL DEFAULT 'NGN' CHECK (currency IN ('NGN')),
    is_paid              boolean          NOT NULL DEFAULT false,
    -- Lowest tier price, kept with the tiers so cards never join them.
    price_from_kobo      bigint           NOT NULL DEFAULT 0 CHECK (price_from_kobo >= 0),
    capacity             integer          NOT NULL DEFAULT 0 CHECK (capacity >= 0),
    -- Vera's cut, fixed when the event is created from the server's setting.
    -- Changing the setting later never changes an event already on sale.
    platform_fee_bps     integer          NOT NULL CHECK (platform_fee_bps BETWEEN 0 AND 10000),
    fee_mode             text             NOT NULL DEFAULT 'absorbed' CHECK (fee_mode IN ('absorbed', 'passed_on')),
    published_at         timestamptz,
    cancelled_at         timestamptz,
    cancellation_reason  text             NOT NULL DEFAULT '' CHECK (char_length(cancellation_reason) <= 300),
    saved_count          integer          NOT NULL DEFAULT 0 CHECK (saved_count >= 0),
    created_at           timestamptz      NOT NULL DEFAULT now(),
    updated_at           timestamptz      NOT NULL DEFAULT now(),
    CHECK (ends_at > starts_at),
    CHECK (status <> 'published' OR published_at IS NOT NULL)
);

CREATE INDEX events_organizer_idx ON events (organizer_id, starts_at DESC);
CREATE INDEX events_live_location_idx ON events USING gist (location) WHERE status = 'published';
CREATE INDEX events_name_trgm_idx ON events USING gin (name gin_trgm_ops) WHERE status = 'published';

CREATE TABLE event_categories (
    event_id    uuid NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    category_id uuid NOT NULL REFERENCES categories (id),
    PRIMARY KEY (event_id, category_id)
);

CREATE INDEX event_categories_category_idx ON event_categories (category_id);

-- What a ticket costs and how many there are. Early-bird and presale are
-- simply tiers whose window opens before the others.
CREATE TABLE ticket_tiers (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id        uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    name            text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 60),
    description     text        NOT NULL DEFAULT '' CHECK (char_length(description) <= 180),
    price_kobo      bigint      NOT NULL CHECK (price_kobo BETWEEN 0 AND 1000000000),
    quantity        integer     NOT NULL CHECK (quantity BETWEEN 1 AND 200000),
    available_from  timestamptz,
    available_until timestamptz,
    sort_order      integer     NOT NULL DEFAULT 0,
    name_key        text        GENERATED ALWAYS AS (lower(name)) STORED,
    created_at      timestamptz NOT NULL DEFAULT now(),
    -- Checked at commit, so one edit can rename "VIP" and add a new "VIP".
    CONSTRAINT ticket_tiers_name_unique UNIQUE (event_id, name_key) DEFERRABLE INITIALLY DEFERRED,
    CHECK (available_until IS NULL OR available_from IS NULL OR available_until > available_from)
);

CREATE INDEX ticket_tiers_event_idx ON ticket_tiers (event_id, sort_order);

-- Each date an event happens. A one-off has one; a series has one per date.
-- A ticket belongs to exactly one date, and stops working after it.
CREATE TABLE event_occurrences (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id     uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    starts_at    timestamptz NOT NULL,
    ends_at      timestamptz NOT NULL,
    status       text        NOT NULL DEFAULT 'scheduled' CHECK (status IN ('scheduled', 'cancelled')),
    cancelled_at timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    CHECK (ends_at > starts_at),
    -- Checked at commit, so a schedule change can slide dates past each other.
    CONSTRAINT event_occurrences_start_unique UNIQUE (event_id, starts_at) DEFERRABLE INITIALLY DEFERRED
);

-- Discovery reads dates that are on and haven't ended.
CREATE INDEX event_occurrences_live_idx ON event_occurrences (starts_at) WHERE status = 'scheduled';
CREATE INDEX event_occurrences_ends_idx ON event_occurrences (event_id, ends_at);

-- Tickets sold per tier per date: each date of a series has the tier's full
-- quantity. Kept by checkout (tickets milestone), which only adds a sale
-- while sold stays within the tier's quantity.
CREATE TABLE tier_sales (
    occurrence_id uuid    NOT NULL REFERENCES event_occurrences (id) ON DELETE CASCADE,
    tier_id       uuid    NOT NULL REFERENCES ticket_tiers (id) ON DELETE CASCADE,
    sold          integer NOT NULL DEFAULT 0 CHECK (sold >= 0),
    PRIMARY KEY (occurrence_id, tier_id)
);

CREATE INDEX tier_sales_tier_idx ON tier_sales (tier_id) WHERE sold > 0;

-- People the organizer has added to run the door. They can check tickets
-- in; they can't edit the event or see its money.
CREATE TABLE event_staff (
    event_id   uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role       text        NOT NULL DEFAULT 'door' CHECK (role IN ('door')),
    added_by   uuid        NOT NULL REFERENCES users (id),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (event_id, user_id)
);

CREATE INDEX event_staff_user_idx ON event_staff (user_id);

CREATE TABLE saved_events (
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    event_id   uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, event_id)
);

CREATE INDEX saved_events_recent_idx ON saved_events (user_id, created_at DESC);

-- +goose StatementBegin
CREATE FUNCTION saved_events_keep_count() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        UPDATE events SET saved_count = saved_count + 1 WHERE id = NEW.event_id;
        RETURN NEW;
    END IF;
    UPDATE events SET saved_count = greatest(saved_count - 1, 0) WHERE id = OLD.event_id;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER saved_events_count
    AFTER INSERT OR DELETE ON saved_events
    FOR EACH ROW EXECUTE FUNCTION saved_events_keep_count();

-- +goose Down
DROP TABLE saved_events;
DROP FUNCTION saved_events_keep_count();
DROP TABLE event_staff;
DROP TABLE tier_sales;
DROP TABLE event_occurrences;
DROP TABLE ticket_tiers;
DROP TABLE event_categories;
DROP TABLE events;
DROP TABLE venues;
DROP TABLE categories;
