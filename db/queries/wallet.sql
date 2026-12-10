-- name: Wallet :one
-- A person's balances, worked out from the ledger, and their payout account.
WITH flows AS (
    SELECT l.to_account AS account, l.amount_kobo AS amount FROM ledger_entries l WHERE l.to_user = sqlc.arg('user_id')::uuid
    UNION ALL
    SELECT l.from_account, -l.amount_kobo FROM ledger_entries l WHERE l.from_user = sqlc.arg('user_id')::uuid
), balances AS (
    SELECT COALESCE(sum(amount) FILTER (WHERE account = 'pending'), 0)::bigint AS pending_kobo,
        COALESCE(sum(amount) FILTER (WHERE account = 'available'), 0)::bigint AS available_kobo,
        COALESCE(sum(amount) FILTER (WHERE account = 'in_flight'), 0)::bigint AS in_flight_kobo
    FROM flows
)
SELECT b.pending_kobo, b.available_kobo, b.in_flight_kobo,
    p.bank_name, p.account_name, p.account_last4, p.changed_at
FROM balances b LEFT JOIN payout_accounts p ON p.user_id = sqlc.arg('user_id')::uuid;

-- name: PendingByDate :many
-- Money waiting on dates that haven't settled yet, and when each date ends.
SELECT l.event_id::uuid AS event_id, e.name AS event_name, l.date_id::uuid AS date_id, d.ends_at,
    sum(CASE WHEN l.to_user = sqlc.arg('user_id')::uuid AND l.to_account = 'pending' THEN l.amount_kobo ELSE 0 END
      - CASE WHEN l.from_user = sqlc.arg('user_id')::uuid AND l.from_account = 'pending' THEN l.amount_kobo ELSE 0 END)::bigint AS amount_kobo
FROM ledger_entries l
JOIN events e ON e.id = l.event_id
JOIN event_occurrences d ON d.id = l.date_id
WHERE (l.to_user = sqlc.arg('user_id')::uuid AND l.to_account = 'pending')
   OR (l.from_user = sqlc.arg('user_id')::uuid AND l.from_account = 'pending')
GROUP BY l.event_id, e.name, l.date_id, d.ends_at
HAVING sum(CASE WHEN l.to_user = sqlc.arg('user_id')::uuid AND l.to_account = 'pending' THEN l.amount_kobo ELSE 0 END
      - CASE WHEN l.from_user = sqlc.arg('user_id')::uuid AND l.from_account = 'pending' THEN l.amount_kobo ELSE 0 END) <> 0
ORDER BY d.ends_at
LIMIT 100;

-- name: Activity :many
-- What moved in and out of a person's wallet, newest first.
SELECT l.id, l.kind, l.amount_kobo, l.currency, l.created_at, l.event_id, e.name::text AS event_name, l.order_id, l.withdrawal_id,
    l.from_account, COALESCE(l.from_user = sqlc.arg('user_id')::uuid, false)::boolean AS from_me,
    l.to_account, COALESCE(l.to_user = sqlc.arg('user_id')::uuid, false)::boolean AS to_me
FROM ledger_entries l LEFT JOIN events e ON e.id = l.event_id
WHERE (l.to_user = sqlc.arg('user_id')::uuid OR l.from_user = sqlc.arg('user_id')::uuid)
  AND (sqlc.narg('before')::bigint IS NULL OR l.id < sqlc.narg('before')::bigint)
ORDER BY l.id DESC
LIMIT sqlc.arg('max')::integer;

-- name: SettleDue :one
-- Moves organizers' money from pending to available once a date has been
-- over for a while. Dates called off are refunded instead, never settled.
WITH due AS (
    SELECT o.id, o.event_id, o.date_id, o.currency FROM orders o
    JOIN event_occurrences d ON d.id = o.date_id AND d.status = 'scheduled'
    WHERE o.status = 'paid' AND o.settled_at IS NULL AND d.ends_at + sqlc.arg('delay')::interval < now()
      AND NOT EXISTS (SELECT 1 FROM refunds r WHERE r.order_id = o.id)
    ORDER BY d.ends_at
    LIMIT 500
    FOR UPDATE OF o SKIP LOCKED
), marked AS (
    UPDATE orders o SET settled_at = now() FROM due WHERE o.id = due.id RETURNING o.id
), amounts AS (
    -- What each person (the organizer, or a reseller) has pending from each order.
    SELECT due.id, due.event_id, due.date_id, due.currency, f.user_id, sum(f.amount)::bigint AS amount
    FROM due JOIN LATERAL (
        SELECT l.to_user AS user_id, l.amount_kobo AS amount FROM ledger_entries l WHERE l.order_id = due.id AND l.to_account = 'pending'
        UNION ALL
        SELECT l.from_user, -l.amount_kobo FROM ledger_entries l WHERE l.order_id = due.id AND l.from_account = 'pending'
    ) f ON true
    GROUP BY due.id, due.event_id, due.date_id, due.currency, f.user_id
), moved AS (
    INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, to_user, amount_kobo, currency, kind, event_id, date_id, order_id)
    SELECT gen_random_uuid(), 'pending', a.user_id, 'available', a.user_id, a.amount, a.currency, 'settlement', a.event_id, a.date_id, a.id
    FROM amounts a WHERE a.amount > 0
    RETURNING amount_kobo
)
SELECT (SELECT count(*) FROM marked)::integer AS orders, COALESCE((SELECT sum(amount_kobo) FROM moved), 0)::bigint AS amount_kobo;

-- name: GetPayoutAccount :one
SELECT * FROM payout_accounts WHERE user_id = $1;

-- name: RemovePayoutAccount :execrows
-- Removes someone's payout account, unless a withdrawal to it is still on
-- its way.
DELETE FROM payout_accounts a WHERE a.user_id = $1
  AND NOT EXISTS (SELECT 1 FROM withdrawals w WHERE w.user_id = a.user_id AND w.status IN ('queued', 'sending'));

-- name: SavePayoutAccount :one
INSERT INTO payout_accounts (user_id, bank_code, bank_name, account_name, account_last4, recipient_code)
VALUES (sqlc.arg('user_id'), sqlc.arg('bank_code'), sqlc.arg('bank_name'), sqlc.arg('account_name'), sqlc.arg('account_last4'), sqlc.arg('recipient_code'))
ON CONFLICT (user_id) DO UPDATE SET bank_code = excluded.bank_code, bank_name = excluded.bank_name,
    account_name = excluded.account_name, account_last4 = excluded.account_last4,
    recipient_code = excluded.recipient_code, changed_at = now()
RETURNING *;

-- name: LockWallet :exec
-- Withdrawals from one wallet go one at a time, so two can't both spend
-- the same balance. Held until the transaction ends.
SELECT pg_advisory_xact_lock(hashtextextended('wallet:' || sqlc.arg('user_id')::text, 0));

-- name: WithdrawContext :one
SELECT
    (COALESCE((SELECT sum(l.amount_kobo) FROM ledger_entries l WHERE l.to_user = sqlc.arg('user_id')::uuid AND l.to_account = 'available'), 0)
   - COALESCE((SELECT sum(l.amount_kobo) FROM ledger_entries l WHERE l.from_user = sqlc.arg('user_id')::uuid AND l.from_account = 'available'), 0))::bigint AS available_kobo,
    COALESCE((SELECT w.id::text FROM withdrawals w WHERE w.user_id = sqlc.arg('user_id')::uuid AND w.idempotency_key = sqlc.narg('idempotency_key')::text), '')::text AS existing_id,
    p.recipient_code, p.bank_name, p.account_name, p.account_last4, p.changed_at
FROM (SELECT 1) one LEFT JOIN payout_accounts p ON p.user_id = sqlc.arg('user_id')::uuid;

-- name: CreateWithdrawal :one
-- The withdrawal and the money leaving the available balance, together.
WITH w AS (
    INSERT INTO withdrawals (user_id, amount_kobo, fee_kobo, cost_kobo, sent_kobo, recipient_code, bank_name, account_name,
        account_last4, reference, idempotency_key)
    VALUES (sqlc.arg('user_id'), sqlc.arg('amount_kobo'), sqlc.arg('fee_kobo'), sqlc.arg('cost_kobo'), sqlc.arg('sent_kobo'),
        sqlc.arg('recipient_code'), sqlc.arg('bank_name'), sqlc.arg('account_name'), sqlc.arg('account_last4'),
        sqlc.arg('reference'), sqlc.narg('idempotency_key'))
    RETURNING *
), moved AS (
    INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, to_user, amount_kobo, currency, kind, withdrawal_id)
    SELECT gen_random_uuid(), 'available', w.user_id, 'in_flight', w.user_id, w.amount_kobo, w.currency, 'withdrawal', w.id FROM w
)
SELECT * FROM w;

-- name: GetWithdrawal :one
SELECT * FROM withdrawals WHERE id = $1 AND user_id = $2;

-- name: ListWithdrawals :many
SELECT * FROM withdrawals WHERE user_id = $1 ORDER BY created_at DESC LIMIT 50;

-- name: ClaimWithdrawals :many
-- Withdrawals to send, or to check on. Claimed for 10 minutes, so two
-- workers never handle the same one.
UPDATE withdrawals w SET next_attempt_at = now() + interval '10 minutes', attempts = w.attempts + 1
WHERE w.id IN (SELECT q.id FROM withdrawals q WHERE q.status IN ('queued', 'sending') AND q.next_attempt_at <= now()
               ORDER BY q.next_attempt_at LIMIT 20 FOR UPDATE SKIP LOCKED)
RETURNING w.*;

-- name: WithdrawalSending :exec
-- Paystack has it and is still working; check again in a while.
UPDATE withdrawals SET status = 'sending', transfer_code = COALESCE(sqlc.narg('transfer_code'), transfer_code),
    next_attempt_at = now() + interval '10 minutes', last_error = ''
WHERE reference = sqlc.arg('reference') AND status IN ('queued', 'sending');

-- name: WithdrawalRetry :exec
-- Paystack said no, or never got it; send again later, backing off.
UPDATE withdrawals SET status = 'queued', last_error = sqlc.arg('error')::text,
    next_attempt_at = now() + (interval '1 minute' * power(2, least(attempts, 10)))
WHERE reference = sqlc.arg('reference') AND status IN ('queued', 'sending');

-- name: WithdrawalPaid :execrows
-- The money arrived: it leaves the wallet for the person's bank, Vera keeps
-- its fee, and Paystack's transfer charge comes out of that fee.
WITH w AS (
    UPDATE withdrawals SET status = 'paid', finished_at = now(), last_error = ''
    WHERE reference = sqlc.arg('reference') AND status IN ('queued', 'sending')
    RETURNING *
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, to_user, amount_kobo, currency, kind, withdrawal_id)
SELECT txn.id, x.from_account, x.from_user, x.to_account, NULL, x.amount, w.currency, x.kind, w.id
FROM w, txn, LATERAL (VALUES
    ('in_flight', w.user_id, 'outside', w.sent_kobo, 'payout'),
    ('in_flight', w.user_id, 'vera', w.fee_kobo, 'payout_fee'),
    ('vera', NULL::uuid, 'paystack_fees', w.cost_kobo, 'processor_fee')
) AS x(from_account, from_user, to_account, amount, kind)
WHERE x.amount > 0;

-- name: WithdrawalFailed :execrows
-- It didn't go through (or bounced back after): the money returns to the
-- person's available balance, fee and all.
WITH prev AS (
    SELECT q.id, q.status AS was FROM withdrawals q WHERE q.reference = sqlc.arg('reference') FOR UPDATE
), w AS (
    UPDATE withdrawals w SET status = 'failed', finished_at = now(), last_error = sqlc.arg('error')::text
    FROM prev WHERE w.id = prev.id AND prev.was IN ('queued', 'sending', 'paid')
    RETURNING w.id, w.user_id, w.amount_kobo, w.fee_kobo, w.sent_kobo, w.currency, prev.was
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, to_user, amount_kobo, currency, kind, withdrawal_id)
SELECT txn.id, x.from_account, x.from_user, 'available', w.user_id, x.amount, w.currency, 'withdrawal_returned', w.id
FROM w, txn, LATERAL (VALUES
    (CASE WHEN w.was = 'paid' THEN 'outside' ELSE 'in_flight' END, CASE WHEN w.was = 'paid' THEN NULL ELSE w.user_id END,
        CASE WHEN w.was = 'paid' THEN w.sent_kobo ELSE w.amount_kobo END),
    ('vera', NULL::uuid, CASE WHEN w.was = 'paid' THEN w.fee_kobo ELSE 0 END)
) AS x(from_account, from_user, amount)
WHERE x.amount > 0;
