-- +goose Up

-- A presale tier: early tickets on their own window, which ends before main
-- sales open and before the event starts (the server checks both).
ALTER TABLE ticket_tiers ADD COLUMN presale boolean NOT NULL DEFAULT false;
ALTER TABLE ticket_tiers ADD CONSTRAINT ticket_tiers_presale_window
    CHECK (NOT presale OR (available_from IS NOT NULL AND available_until IS NOT NULL));

-- +goose Down
ALTER TABLE ticket_tiers DROP CONSTRAINT ticket_tiers_presale_window;
ALTER TABLE ticket_tiers DROP COLUMN presale;
