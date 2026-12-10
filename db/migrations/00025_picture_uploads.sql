-- +goose Up
-- Profile and event pictures upload through the same signed permissions as
-- post media.
ALTER TABLE uploads DROP CONSTRAINT uploads_purpose_check;
ALTER TABLE uploads ADD CONSTRAINT uploads_purpose_check CHECK (purpose IN ('post_media', 'avatar', 'event_image'));

-- +goose Down
DELETE FROM uploads WHERE purpose IN ('avatar', 'event_image');
ALTER TABLE uploads DROP CONSTRAINT uploads_purpose_check;
ALTER TABLE uploads ADD CONSTRAINT uploads_purpose_check CHECK (purpose IN ('post_media'));
