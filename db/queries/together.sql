-- Together: a group for one date of an event, its owner, the friends they
-- invite, the tickets the owner sends them, and the friends paying back.

-- name: CreateGroup :one
-- Makes the group (with its chat) for a date that's on and still to come,
-- or finds the one this person already has for it.
WITH target AS (
    SELECT d.id AS date_id, e.id AS event_id, left(e.name, 80) AS title
    FROM event_occurrences d JOIN events e ON e.id = d.event_id
    WHERE d.id = sqlc.arg('date_id')::uuid AND d.status = 'scheduled' AND e.status = 'published' AND d.ends_at > now()
), existing AS (
    SELECT g.id FROM together_groups g WHERE g.owner_id = sqlc.arg('owner_id')::uuid AND g.date_id = sqlc.arg('date_id')::uuid
), convo AS (
    INSERT INTO conversations (kind, title, created_by)
    SELECT 'group', t.title, sqlc.arg('owner_id')::uuid FROM target t WHERE NOT EXISTS (SELECT 1 FROM existing)
    RETURNING id
), grp AS (
    INSERT INTO together_groups (event_id, date_id, owner_id, conversation_id)
    SELECT t.event_id, t.date_id, sqlc.arg('owner_id')::uuid, c.id FROM target t, convo c
    ON CONFLICT (owner_id, date_id) DO NOTHING
    RETURNING id
), owner_member AS (
    INSERT INTO together_members (group_id, user_id, status, responded_at)
    SELECT id, sqlc.arg('owner_id')::uuid, 'joined', now() FROM grp
), owner_chat AS (
    INSERT INTO conversation_members (conversation_id, user_id)
    SELECT c.id, sqlc.arg('owner_id')::uuid FROM convo c, grp
)
SELECT
    EXISTS (SELECT 1 FROM target) AS date_ok,
    COALESCE((SELECT id::text FROM grp), (SELECT id::text FROM existing), '')::text AS group_id;

-- name: FindGroup :one
SELECT id FROM together_groups WHERE owner_id = sqlc.arg('owner_id')::uuid AND date_id = sqlc.arg('date_id')::uuid;

-- name: GroupView :one
-- A group as one of its people sees it: the date, who's in or invited, and
-- the shares: all of them for the owner, only your own for a friend.
SELECT
    g.id, g.event_id, g.date_id, g.owner_id, g.conversation_id,
    e.name AS event_name, e.image_url AS event_image_url, d.starts_at, d.ends_at,
    (d.status = 'scheduled' AND d.ends_at > now())::boolean AS open,
    me.status AS my_status,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('userId', u.id, 'fullName', u.full_name, 'handle', u.handle,
                         'avatarUrl', u.avatar_url, 'status', m.status) ORDER BY m.invited_at, u.id)
        FROM together_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL
        WHERE m.group_id = g.id AND m.status IN ('invited', 'joined')), '[]')::jsonb AS members,
    COALESCE((
        SELECT jsonb_agg(jsonb_build_object('id', s.id, 'ticketId', s.ticket_id, 'memberId', s.member_id,
                         'amountKobo', s.amount_kobo, 'feeKobo', s.fee_kobo, 'totalKobo', s.amount_kobo + s.fee_kobo,
                         'status', s.status, 'ticketAccepted', tt.status = 'accepted', 'offerStatus', tt.status,
                         'createdAt', s.created_at, 'paidAt', s.paid_at) ORDER BY s.created_at, s.id)
        FROM together_shares s JOIN ticket_transfers tt ON tt.id = s.transfer_id
        WHERE s.group_id = g.id AND s.status <> 'cancelled'
          AND (g.owner_id = sqlc.arg('viewer_id')::uuid OR s.member_id = sqlc.arg('viewer_id')::uuid)), '[]')::jsonb AS shares
FROM together_groups g
JOIN together_members me ON me.group_id = g.id AND me.user_id = sqlc.arg('viewer_id')::uuid AND me.status IN ('invited', 'joined')
JOIN events e ON e.id = g.event_id
JOIN event_occurrences d ON d.id = g.date_id
WHERE g.id = sqlc.arg('group_id')::uuid;

-- name: MyGroups :many
-- Groups someone is in or invited to, soonest date first; one date's only
-- when asked.
SELECT g.id, g.event_id, g.date_id, g.owner_id, e.name AS event_name, d.starts_at, me.status AS my_status,
    (SELECT count(*) FROM together_members m WHERE m.group_id = g.id AND m.status = 'joined')::integer AS joined_count
FROM together_members me
JOIN together_groups g ON g.id = me.group_id
JOIN events e ON e.id = g.event_id
JOIN event_occurrences d ON d.id = g.date_id
WHERE me.user_id = sqlc.arg('viewer_id')::uuid AND me.status IN ('invited', 'joined')
  AND d.ends_at > now() - interval '1 day'
  AND (sqlc.narg('date_id')::uuid IS NULL OR g.date_id = sqlc.narg('date_id')::uuid)
ORDER BY d.starts_at, g.id
LIMIT 50;

-- name: Invite :one
-- The owner asks people in, while the date is still to come: never
-- themselves, a deleted account, anyone across a block, or someone already
-- in or asked. Someone who declined or left can be asked again. A group
-- holds 12 people; if the new ones don't all fit, nobody is added.
WITH grp AS (
    SELECT g.id, g.owner_id, e.name AS event_name FROM together_groups g
    JOIN events e ON e.id = g.event_id
    JOIN event_occurrences d ON d.id = g.date_id
    WHERE g.id = sqlc.arg('group_id')::uuid AND g.owner_id = sqlc.arg('owner_id')::uuid
      AND d.status = 'scheduled' AND d.ends_at > now()
    FOR UPDATE OF g
), candidates AS (
    SELECT u.id FROM users u, grp
    WHERE u.id = ANY (sqlc.arg('user_ids')::uuid[]) AND u.deleted_at IS NULL AND u.id <> grp.owner_id
      AND NOT EXISTS (
          SELECT 1 FROM blocks b
          WHERE (b.blocker_id = u.id AND b.blocked_id = grp.owner_id) OR (b.blocker_id = grp.owner_id AND b.blocked_id = u.id))
      AND NOT EXISTS (SELECT 1 FROM together_members m WHERE m.group_id = grp.id AND m.user_id = u.id AND m.status IN ('invited', 'joined'))
), room AS (
    SELECT 12 - (SELECT count(*) FROM together_members m, grp WHERE m.group_id = grp.id AND m.status IN ('invited', 'joined')) AS places
), added AS (
    INSERT INTO together_members (group_id, user_id, status)
    SELECT grp.id, c.id, 'invited' FROM grp, candidates c, room
    WHERE (SELECT count(*) FROM candidates) <= room.places
    ON CONFLICT (group_id, user_id) DO UPDATE SET status = 'invited', invited_at = now(), responded_at = NULL, last_reminded_at = NULL
    RETURNING user_id
)
SELECT
    EXISTS (SELECT 1 FROM grp) AS is_owner,
    ((SELECT count(*) FROM candidates) <= (SELECT places FROM room))::boolean AS fits,
    ARRAY(SELECT user_id FROM added ORDER BY user_id)::uuid[] AS invited,
    COALESCE((SELECT event_name FROM grp), '')::text AS event_name,
    COALESCE((SELECT full_name FROM users WHERE id = sqlc.arg('owner_id')::uuid), '')::text AS owner_name;

-- name: Respond :one
-- Someone invited says yes (joining the chat) or no.
WITH responded AS (
    UPDATE together_members SET status = CASE WHEN sqlc.arg('accept')::boolean THEN 'joined' ELSE 'declined' END, responded_at = now()
    WHERE group_id = sqlc.arg('group_id')::uuid AND user_id = sqlc.arg('user_id')::uuid AND status = 'invited'
    RETURNING group_id
), grp AS (
    SELECT g.id, g.conversation_id, g.owner_id, g.event_id FROM together_groups g JOIN responded r ON r.group_id = g.id
), chat AS (
    INSERT INTO conversation_members (conversation_id, user_id)
    SELECT conversation_id, sqlc.arg('user_id')::uuid FROM grp WHERE sqlc.arg('accept')::boolean
    ON CONFLICT (conversation_id, user_id) DO UPDATE SET left_at = NULL
)
SELECT EXISTS (SELECT 1 FROM grp) AS responded,
    COALESCE((SELECT owner_id::text FROM grp), '')::text AS owner_id,
    COALESCE((SELECT event_id::text FROM grp), '')::text AS event_id,
    COALESCE((SELECT e.name FROM grp JOIN events e ON e.id = grp.event_id), '')::text AS event_name,
    COALESCE((SELECT full_name FROM users WHERE id = sqlc.arg('user_id')::uuid), '')::text AS member_name;

-- name: Leave :one
-- A friend leaves (the owner can't: the group is theirs). They leave the
-- chat too; tickets they got and what they owe stay as they are.
WITH gone AS (
    UPDATE together_members m SET status = 'left', responded_at = now()
    FROM together_groups g
    WHERE m.group_id = sqlc.arg('group_id')::uuid AND m.user_id = sqlc.arg('user_id')::uuid
      AND m.status IN ('invited', 'joined') AND g.id = m.group_id AND g.owner_id <> m.user_id
    RETURNING g.conversation_id
), unchatted AS (
    UPDATE conversation_members cm SET left_at = now()
    FROM gone WHERE cm.conversation_id = gone.conversation_id AND cm.user_id = sqlc.arg('user_id')::uuid
)
SELECT EXISTS (SELECT 1 FROM gone) AS left_group;

-- name: Remind :one
-- The owner reminds someone who hasn't answered, at most once a day.
WITH target AS (
    SELECT m.group_id, m.user_id, m.last_reminded_at FROM together_members m
    JOIN together_groups g ON g.id = m.group_id
    WHERE m.group_id = sqlc.arg('group_id')::uuid AND m.user_id = sqlc.arg('user_id')::uuid
      AND g.owner_id = sqlc.arg('owner_id')::uuid AND m.status = 'invited'
), reminded AS (
    UPDATE together_members m SET last_reminded_at = now()
    FROM target t
    WHERE m.group_id = t.group_id AND m.user_id = t.user_id
      AND (t.last_reminded_at IS NULL OR t.last_reminded_at < now() - interval '24 hours')
    RETURNING m.user_id
)
SELECT EXISTS (SELECT 1 FROM target) AS invited,
    EXISTS (SELECT 1 FROM reminded) AS reminded,
    COALESCE((SELECT e.name FROM together_groups g JOIN events e ON e.id = g.event_id WHERE g.id = sqlc.arg('group_id')::uuid), '')::text AS event_name,
    COALESCE((SELECT full_name FROM users WHERE id = sqlc.arg('owner_id')::uuid), '')::text AS owner_name;

-- name: ShareCheck :one
-- Before the owner sends a ticket to a friend: is it their group, has the
-- friend joined, and is the ticket the owner's, unused, for the group's
-- date? Shares for this ticket whose offer was declined or withdrawn are
-- closed first, so the ticket can be offered again.
WITH stale AS (
    UPDATE together_shares s SET status = 'cancelled', updated_at = now()
    FROM ticket_transfers t
    WHERE s.ticket_id = sqlc.arg('ticket_id')::uuid AND s.status IN ('open', 'on_me')
      AND t.id = s.transfer_id AND t.status NOT IN ('pending', 'accepted')
    RETURNING s.id
)
SELECT
    (g.owner_id = sqlc.arg('owner_id')::uuid)::boolean AS is_owner,
    EXISTS (SELECT 1 FROM together_members m WHERE m.group_id = g.id AND m.user_id = sqlc.arg('member_id')::uuid AND m.status = 'joined'
            AND m.user_id <> g.owner_id) AS member_joined,
    COALESCE((SELECT k.unit_total_kobo FROM tickets k
              WHERE k.id = sqlc.arg('ticket_id')::uuid AND k.holder_id = sqlc.arg('owner_id')::uuid
                AND k.status = 'valid' AND k.date_id = g.date_id), -1)::bigint AS price_kobo,
    (SELECT count(*) FROM stale)::integer AS closed
FROM together_groups g
WHERE g.id = sqlc.arg('group_id')::uuid;

-- name: InsertShare :one
INSERT INTO together_shares (group_id, ticket_id, transfer_id, owner_id, member_id, amount_kobo, fee_kobo, status)
VALUES (sqlc.arg('group_id'), sqlc.arg('ticket_id'), sqlc.arg('transfer_id'), sqlc.arg('owner_id'), sqlc.arg('member_id'),
        sqlc.arg('amount_kobo'), sqlc.arg('fee_kobo'), sqlc.arg('status'))
RETURNING id;

-- name: OnMe :one
-- The owner lets a friend off paying.
UPDATE together_shares SET status = 'on_me', updated_at = now()
WHERE id = sqlc.arg('share_id')::uuid AND owner_id = sqlc.arg('owner_id')::uuid AND status = 'open'
RETURNING member_id, group_id;

-- name: Nudge :one
-- The owner reminds a friend who owes them, at most once a day.
WITH target AS (
    SELECT s.id, s.member_id, s.last_nudged_at, s.amount_kobo + s.fee_kobo AS total_kobo, g.event_id
    FROM together_shares s JOIN together_groups g ON g.id = s.group_id
    WHERE s.id = sqlc.arg('share_id')::uuid AND s.owner_id = sqlc.arg('owner_id')::uuid AND s.status = 'open'
), nudged AS (
    UPDATE together_shares s SET last_nudged_at = now()
    FROM target t WHERE s.id = t.id AND (t.last_nudged_at IS NULL OR t.last_nudged_at < now() - interval '24 hours')
    RETURNING s.id
)
SELECT EXISTS (SELECT 1 FROM target) AS owes,
    EXISTS (SELECT 1 FROM nudged) AS nudged,
    COALESCE((SELECT member_id::text FROM target), '')::text AS member_id,
    COALESCE((SELECT total_kobo FROM target), 0)::bigint AS total_kobo,
    COALESCE((SELECT event_id::text FROM target), '')::text AS event_id,
    COALESCE((SELECT e.name FROM target t JOIN events e ON e.id = t.event_id), '')::text AS event_name,
    COALESCE((SELECT full_name FROM users WHERE id = sqlc.arg('owner_id')::uuid), '')::text AS owner_name;

-- name: ShareToPay :one
-- A friend's own open share, once they've accepted the ticket, while the
-- date is still on.
SELECT s.id, s.amount_kobo, s.fee_kobo, s.currency, s.payment_reference, s.authorization_url, s.status,
    (tt.status = 'accepted')::boolean AS ticket_accepted,
    (d.status = 'scheduled')::boolean AS date_on,
    u.email AS member_email, g.event_id, s.group_id,
    (s.updated_at < now() - interval '10 minutes')::boolean AS payment_stale
FROM together_shares s
JOIN ticket_transfers tt ON tt.id = s.transfer_id
JOIN together_groups g ON g.id = s.group_id
JOIN event_occurrences d ON d.id = g.date_id
JOIN users u ON u.id = s.member_id
WHERE s.id = sqlc.arg('share_id')::uuid AND s.member_id = sqlc.arg('member_id')::uuid;

-- name: SetSharePayment :execrows
-- Keeps the first payment started; a second, racing one is dropped.
UPDATE together_shares SET payment_reference = sqlc.arg('reference')::text, authorization_url = sqlc.arg('authorization_url')::text, updated_at = now()
WHERE id = sqlc.arg('share_id')::uuid AND payment_reference IS NULL;

-- name: SetSharePaymentURL :exec
UPDATE together_shares SET authorization_url = sqlc.arg('authorization_url')::text, updated_at = now()
WHERE id = sqlc.arg('share_id')::uuid AND payment_reference = sqlc.arg('reference')::text;

-- name: ReleaseSharePayment :exec
-- A payment that came to nothing: the friend can start another.
UPDATE together_shares SET payment_reference = NULL, authorization_url = NULL, updated_at = now()
WHERE id = sqlc.arg('share_id')::uuid AND payment_reference = sqlc.arg('reference')::text AND status = 'open';

-- name: LockShareByReference :one
SELECT s.id, s.status, s.amount_kobo, s.fee_kobo, s.currency, s.owner_id, s.member_id, g.event_id, mu.full_name AS member_name
FROM together_shares s JOIN together_groups g ON g.id = s.group_id JOIN users mu ON mu.id = s.member_id
WHERE s.payment_reference = sqlc.arg('reference')::text
FOR UPDATE OF s;

-- name: MarkSharePaid :exec
-- Paid: the ticket's price goes into the owner's wallet as pending, and
-- settles like a sale once the date is over; the fee the friend paid on top
-- is Vera's, and Vera pays Paystack's charge.
WITH paid AS (
    UPDATE together_shares SET status = 'paid', paid_at = sqlc.arg('paid_at')::timestamptz,
        processor_fee_kobo = sqlc.arg('processor_fee_kobo')::bigint, updated_at = now()
    WHERE id = sqlc.arg('share_id')::uuid AND status = 'open'
    RETURNING id, owner_id, amount_kobo, fee_kobo, processor_fee_kobo, currency, group_id
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, to_account, to_user, amount_kobo, currency, kind, event_id, date_id, together_share_id)
SELECT txn.id, x.from_account, x.to_account, x.to_user, x.amount, p.currency, x.kind, g.event_id,
    CASE WHEN x.to_account = 'pending' THEN g.date_id END, p.id
FROM paid p JOIN together_groups g ON g.id = p.group_id, txn, LATERAL (VALUES
    ('outside', 'pending', p.owner_id, p.amount_kobo, 'payback'),
    ('outside', 'vera', NULL::uuid, p.fee_kobo, 'fee'),
    ('vera', 'paystack_fees', NULL::uuid, p.processor_fee_kobo, 'processor_fee')
) AS x(from_account, to_account, to_user, amount, kind)
WHERE x.amount > 0;

-- name: MarkShareRefundDue :exec
-- A payment that can't be used (the share was waived or cancelled, or the
-- amount was wrong) is given back.
UPDATE together_shares SET status = 'refund_due', processor_fee_kobo = sqlc.arg('processor_fee_kobo')::bigint, updated_at = now()
WHERE id = sqlc.arg('share_id')::uuid AND status IN ('open', 'on_me', 'cancelled');

-- name: CancelOpenShares :execrows
-- Shares for dates called off before anyone paid are over.
UPDATE together_shares s SET status = 'cancelled', updated_at = now()
FROM together_groups g JOIN event_occurrences d ON d.id = g.date_id
WHERE s.group_id = g.id AND s.status IN ('open', 'on_me') AND d.status = 'cancelled';

-- name: ShareRefundsDue :many
-- Paid shares for dates called off, and payments that couldn't be used.
SELECT s.id, s.status, s.payment_reference::text AS payment_reference, (s.amount_kobo + s.fee_kobo)::bigint AS total_kobo, s.currency
FROM together_shares s
JOIN together_groups g ON g.id = s.group_id
JOIN event_occurrences d ON d.id = g.date_id
WHERE s.payment_reference IS NOT NULL
  AND (s.status = 'refund_due' OR (s.status = 'paid' AND d.status = 'cancelled'))
ORDER BY s.updated_at
LIMIT 100;

-- name: MarkShareRefunded :exec
-- The friend has their money back. For a paid share, the owner gives back
-- the price and Vera the fee it took; Paystack's charge stays with Vera.
WITH done AS (
    UPDATE together_shares SET status = 'refunded', refunded_at = now(), updated_at = now()
    WHERE id = sqlc.arg('share_id')::uuid AND status IN ('paid', 'refund_due')
    RETURNING id, status, owner_id, amount_kobo, fee_kobo, processor_fee_kobo, currency, group_id, settled_at,
        (sqlc.arg('was_paid')::boolean) AS was_paid
), txn AS (SELECT gen_random_uuid() AS id)
INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, amount_kobo, currency, kind, event_id, date_id, together_share_id)
SELECT txn.id, x.from_account, x.from_user, x.to_account, x.amount, d.currency, x.kind, g.event_id,
    CASE WHEN x.from_account = 'pending' THEN g.date_id END, d.id
FROM done d JOIN together_groups g ON g.id = d.group_id, txn, LATERAL (VALUES
    -- Out of pending until the payback has settled, then out of available.
    (CASE WHEN d.settled_at IS NULL THEN 'pending' ELSE 'available' END, d.owner_id, 'outside',
        CASE WHEN d.was_paid THEN d.amount_kobo ELSE 0 END, 'payback_refund'),
    ('vera', NULL::uuid, 'outside', CASE WHEN d.was_paid THEN d.fee_kobo ELSE 0 END, 'refund'),
    -- A payment that never counted: Vera bears what Paystack kept.
    ('vera', NULL::uuid, 'paystack_fees', CASE WHEN d.was_paid THEN 0 ELSE COALESCE(d.processor_fee_kobo, 0) END, 'processor_fee')
) AS x(from_account, from_user, to_account, amount, kind)
WHERE x.amount > 0;

-- name: IsGroupMember :one
SELECT EXISTS (
    SELECT 1 FROM together_members WHERE group_id = sqlc.arg('group_id')::uuid AND user_id = sqlc.arg('user_id')::uuid AND status IN ('invited', 'joined')
);

-- name: SettlePaybacks :one
-- Moves paybacks from pending to available once their date has been over
-- for a while, the same as sales. Dates called off are refunded instead.
WITH due AS (
    SELECT s.id, s.owner_id, s.amount_kobo, s.currency, g.event_id, g.date_id FROM together_shares s
    JOIN together_groups g ON g.id = s.group_id
    JOIN event_occurrences d ON d.id = g.date_id AND d.status = 'scheduled'
    WHERE s.status = 'paid' AND s.settled_at IS NULL AND d.ends_at + sqlc.arg('delay')::interval < now()
    ORDER BY d.ends_at
    LIMIT 500
    FOR UPDATE OF s SKIP LOCKED
), marked AS (
    UPDATE together_shares s SET settled_at = now() FROM due WHERE s.id = due.id RETURNING s.id
), moved AS (
    INSERT INTO ledger_entries (txn_id, from_account, from_user, to_account, to_user, amount_kobo, currency, kind, event_id, date_id, together_share_id)
    SELECT gen_random_uuid(), 'pending', due.owner_id, 'available', due.owner_id, due.amount_kobo, due.currency, 'settlement',
        due.event_id, due.date_id, due.id
    FROM due WHERE due.amount_kobo > 0
    RETURNING 1
)
SELECT (SELECT count(*) FROM marked)::integer AS shares;
