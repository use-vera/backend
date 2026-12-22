-- +goose Up

-- Someone the team gave Vera without the daily limit. Only the admin
-- command sets it; nothing the person sends can.
ALTER TABLE assistant_settings ADD COLUMN unlimited boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE assistant_settings DROP COLUMN unlimited;
