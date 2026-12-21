-- +goose Up

-- Two ways to promote an event: featured (a place among the featured events
-- on Home, in the event's city) and banner (a picture at the top of Home,
-- everywhere). Places and prices live here, not in code, so the team can
-- change them. A format is only sold while on_sale.
CREATE TABLE ad_formats (
    format         text PRIMARY KEY CHECK (format IN ('featured', 'banner')),
    places_per_day integer     NOT NULL CHECK (places_per_day BETWEEN 1 AND 50),
    on_sale        boolean     NOT NULL,
    updated_at     timestamptz NOT NULL DEFAULT now()
);

-- What each length of run costs. The lengths listed are the ones on offer.
CREATE TABLE ad_prices (
    format     text    NOT NULL REFERENCES ad_formats (format),
    days       integer NOT NULL CHECK (days BETWEEN 1 AND 30),
    price_kobo bigint  NOT NULL CHECK (price_kobo > 0),
    PRIMARY KEY (format, days)
);

-- Featured keeps today's ₦2,000 a day. The banner prices are placeholders,
-- and banners aren't on sale until the real ones are in.
INSERT INTO ad_formats (format, places_per_day, on_sale) VALUES ('featured', 10, true), ('banner', 5, false);
INSERT INTO ad_prices (format, days, price_kobo)
SELECT f.format, d.days, f.per_day * d.days
FROM (VALUES ('featured', 200000::bigint), ('banner', 500000::bigint)) AS f (format, per_day),
     (VALUES (1), (3), (7), (14), (30)) AS d (days);

-- One booking can buy both. A banner's picture is reviewed by the team
-- before it's shown; featured shows the event's own page, so it isn't.
ALTER TABLE featured_bookings
    ADD COLUMN formats          text[] NOT NULL DEFAULT '{featured}'
        CHECK (cardinality(formats) BETWEEN 1 AND 2 AND formats <@ ARRAY['featured', 'banner']),
    ADD COLUMN banner_upload_id uuid,
    ADD COLUMN banner_url       text,
    ADD COLUMN review           text CHECK (review IN ('waiting', 'approved', 'refused')),
    ADD COLUMN review_note      text NOT NULL DEFAULT '',
    ADD COLUMN reviewed_by      uuid REFERENCES users (id),
    ADD COLUMN reviewed_at      timestamptz,
    ADD CONSTRAINT featured_bookings_banner_check
        CHECK (('banner' = ANY (formats)) = (banner_url IS NOT NULL) AND (banner_url IS NOT NULL) = (review IS NOT NULL));
CREATE INDEX featured_bookings_organizer_idx ON featured_bookings (organizer_id, created_at DESC);

-- Places are counted per format. How many a day has is the format's
-- setting, checked as each place is taken.
ALTER TABLE featured_days ADD COLUMN format text NOT NULL DEFAULT 'featured' REFERENCES ad_formats (format);
ALTER TABLE featured_days DROP CONSTRAINT featured_days_pkey, ADD PRIMARY KEY (format, day);
ALTER TABLE featured_days DROP CONSTRAINT featured_days_taken_check, ADD CONSTRAINT featured_days_taken_check CHECK (taken >= 0);
ALTER TABLE featured_slots ADD COLUMN format text NOT NULL DEFAULT 'featured' REFERENCES ad_formats (format);
ALTER TABLE featured_slots DROP CONSTRAINT featured_slots_pkey, ADD PRIMARY KEY (format, day, event_id);

ALTER TABLE uploads DROP CONSTRAINT uploads_purpose_check;
ALTER TABLE uploads ADD CONSTRAINT uploads_purpose_check
    CHECK (purpose IN ('post_media', 'avatar', 'event_image', 'vendor_image', 'ad_banner'));

-- +goose Down
-- Fails on purpose once a banner has been sold: those bookings are money.
ALTER TABLE uploads DROP CONSTRAINT uploads_purpose_check;
DELETE FROM uploads WHERE purpose = 'ad_banner';
ALTER TABLE uploads ADD CONSTRAINT uploads_purpose_check CHECK (purpose IN ('post_media', 'avatar', 'event_image', 'vendor_image'));
ALTER TABLE featured_slots DROP CONSTRAINT featured_slots_pkey, ADD PRIMARY KEY (day, event_id);
ALTER TABLE featured_slots DROP COLUMN format;
ALTER TABLE featured_days DROP CONSTRAINT featured_days_pkey, ADD PRIMARY KEY (day);
ALTER TABLE featured_days DROP CONSTRAINT featured_days_taken_check, ADD CONSTRAINT featured_days_taken_check CHECK (taken BETWEEN 0 AND 10);
ALTER TABLE featured_days DROP COLUMN format;
DROP INDEX featured_bookings_organizer_idx;
ALTER TABLE featured_bookings DROP COLUMN formats, DROP COLUMN banner_upload_id, DROP COLUMN banner_url, DROP COLUMN review,
    DROP COLUMN review_note, DROP COLUMN reviewed_by, DROP COLUMN reviewed_at;
DROP TABLE ad_prices;
DROP TABLE ad_formats;
