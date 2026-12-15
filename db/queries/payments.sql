-- name: SavedCards :many
SELECT id, brand, last4, exp_month, exp_year, bank FROM saved_cards WHERE user_id = $1 ORDER BY last_used_at DESC, id LIMIT 10;

-- name: SavedCard :one
SELECT id, token_sealed, exp_month, exp_year FROM saved_cards WHERE id = $1 AND user_id = $2;

-- name: CardUsed :exec
UPDATE saved_cards SET last_used_at = now() WHERE id = $1;

-- name: RemoveCard :one
DELETE FROM saved_cards WHERE id = $1 AND user_id = $2 RETURNING token_sealed;

-- name: AskToSaveCard :exec
INSERT INTO card_save_requests (reference, user_id, email) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING;

-- name: AskedToSave :one
SELECT EXISTS (SELECT 1 FROM card_save_requests WHERE reference = $1);

-- name: TakeSaveRequest :one
-- Used once: whichever of the webhook and a verify is first saves the card.
DELETE FROM card_save_requests r USING users u
WHERE r.reference = $1 AND u.id = r.user_id AND u.deleted_at IS NULL
RETURNING r.user_id, r.email;

-- name: SaveCard :exec
-- The same card again replaces its token, and keeps its id.
INSERT INTO saved_cards (id, user_id, signature, token_sealed, brand, last4, exp_month, exp_year, bank)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: CardBySignature :one
SELECT id FROM saved_cards WHERE user_id = $1 AND signature = $2 FOR UPDATE;

-- name: RefreshCard :exec
UPDATE saved_cards SET token_sealed = $2, brand = $3, exp_month = $4, exp_year = $5, bank = $6, last_used_at = now() WHERE id = $1;

-- name: ForgetOldSaveRequests :execrows
-- Payments that never happened. Two days covers the slowest transfer.
DELETE FROM card_save_requests WHERE created_at < now() - interval '2 days';
