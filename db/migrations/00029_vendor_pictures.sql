-- +goose Up
-- Vendor logos, shop photos and item photos have their own folder.
ALTER TABLE uploads DROP CONSTRAINT uploads_purpose_check;
ALTER TABLE uploads ADD CONSTRAINT uploads_purpose_check CHECK (purpose IN ('post_media', 'avatar', 'event_image', 'vendor_image'));

-- +goose Down
DELETE FROM uploads WHERE purpose = 'vendor_image';
ALTER TABLE uploads DROP CONSTRAINT uploads_purpose_check;
ALTER TABLE uploads ADD CONSTRAINT uploads_purpose_check CHECK (purpose IN ('post_media', 'avatar', 'event_image'));
