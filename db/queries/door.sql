-- name: CheckIn :one
-- Online check-in: one statement. It only succeeds for a valid ticket of
-- this date, with the current barcode version, inside the date's door
-- window, scanned by the organizer or someone on the door staff.
UPDATE tickets k SET status = 'used', used_at = now(), used_by = sqlc.arg('staff_id')::uuid
FROM event_occurrences d, events e, ticket_tiers t, users h
WHERE k.id = sqlc.arg('ticket_id')::uuid AND k.date_id = sqlc.arg('date_id')::uuid
  AND k.status = 'valid' AND k.barcode_version = sqlc.arg('version')::integer
  AND d.id = k.date_id AND d.status = 'scheduled'
  AND now() >= d.starts_at - make_interval(mins => e.door_opens_minutes) AND now() <= d.ends_at + sqlc.arg('late')::interval
  AND e.id = k.event_id
  AND (e.organizer_id = sqlc.arg('staff_id')::uuid
       OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('staff_id')::uuid))
  AND t.id = k.tier_id AND h.id = k.holder_id
  -- At the venue: unless staff override, a recent location from the
  -- holder's phone that's outside the event's radius (allowing for its
  -- accuracy) keeps them out. No recent location: no check.
  AND (sqlc.arg('override')::boolean OR NOT EXISTS (
      SELECT 1 FROM ticket_locations tl
      WHERE tl.ticket_id = k.id AND tl.reported_at > now() - interval '30 minutes'
        AND ST_Distance(tl.location, e.location) > e.geofence_radius_m + LEAST(tl.accuracy_m, 200)))
RETURNING k.id, k.code, k.order_id, t.name AS tier_name,
    COALESCE(NULLIF(k.attendee_name, ''), h.full_name)::text AS name, h.avatar_url,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('orderId', oa.order_id, 'variantId', oa.variant_id, 'name', a.name, 'variant', v.name,
        'quantity', oa.quantity, 'redeemed', oa.redeemed, 'location', a.location))
        FROM order_add_ons oa JOIN add_ons a ON a.id = oa.add_on_id JOIN add_on_variants v ON v.id = oa.variant_id
        WHERE oa.order_id = k.order_id AND a.redemption = 'door'), '[]')::jsonb AS door_add_ons;

-- name: CheckInByCode :one
-- The same, for a code typed in at the door.
UPDATE tickets k SET status = 'used', used_at = now(), used_by = sqlc.arg('staff_id')::uuid
FROM event_occurrences d, events e, ticket_tiers t, users h
WHERE k.code = sqlc.arg('code')::text AND k.date_id = sqlc.arg('date_id')::uuid AND k.status = 'valid'
  AND d.id = k.date_id AND d.status = 'scheduled'
  AND now() >= d.starts_at - make_interval(mins => e.door_opens_minutes) AND now() <= d.ends_at + sqlc.arg('late')::interval
  AND e.id = k.event_id
  AND (e.organizer_id = sqlc.arg('staff_id')::uuid
       OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('staff_id')::uuid))
  AND t.id = k.tier_id AND h.id = k.holder_id
  -- At the venue: unless staff override, a recent location from the
  -- holder's phone that's outside the event's radius (allowing for its
  -- accuracy) keeps them out. No recent location: no check.
  AND (sqlc.arg('override')::boolean OR NOT EXISTS (
      SELECT 1 FROM ticket_locations tl
      WHERE tl.ticket_id = k.id AND tl.reported_at > now() - interval '30 minutes'
        AND ST_Distance(tl.location, e.location) > e.geofence_radius_m + LEAST(tl.accuracy_m, 200)))
RETURNING k.id, k.code, k.order_id, t.name AS tier_name,
    COALESCE(NULLIF(k.attendee_name, ''), h.full_name)::text AS name, h.avatar_url,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('orderId', oa.order_id, 'variantId', oa.variant_id, 'name', a.name, 'variant', v.name,
        'quantity', oa.quantity, 'redeemed', oa.redeemed, 'location', a.location))
        FROM order_add_ons oa JOIN add_ons a ON a.id = oa.add_on_id JOIN add_on_variants v ON v.id = oa.variant_id
        WHERE oa.order_id = k.order_id AND a.redemption = 'door'), '[]')::jsonb AS door_add_ons;

-- name: ExplainScan :one
-- Why a scan didn't check a ticket in. Only run when it didn't.
SELECT k.id, k.status, k.date_id, k.barcode_version, k.used_at, d.status AS date_status, d.starts_at, d.ends_at, e.door_opens_minutes,
    COALESCE(NULLIF(k.attendee_name, ''), h.full_name)::text AS name, u.full_name AS used_by_name,
    (e.organizer_id = sqlc.arg('staff_id')::uuid
     OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('staff_id')::uuid)) AS allowed,
    e.geofence_radius_m,
    -- How far the holder's phone last was from the venue, if it said recently (-1: it didn't).
    COALESCE((SELECT round(ST_Distance(tl.location, e.location))::integer - LEAST(tl.accuracy_m, 200) FROM ticket_locations tl
              WHERE tl.ticket_id = k.id AND tl.reported_at > now() - interval '30 minutes'), -1)::integer AS distance_m
FROM tickets k
JOIN event_occurrences d ON d.id = k.date_id
JOIN events e ON e.id = k.event_id
JOIN users h ON h.id = k.holder_id
LEFT JOIN users u ON u.id = k.used_by
WHERE (k.id = sqlc.narg('ticket_id')::uuid OR k.code = sqlc.narg('code')::text);

-- name: DoorAccess :one
-- Whether someone may work the door of a date, and the date's details.
SELECT e.id AS event_id, e.name AS event_name, e.organizer_id, e.door_opens_minutes, d.id AS date_id, d.starts_at, d.ends_at, d.status AS date_status,
    (e.organizer_id = sqlc.arg('user_id')::uuid
     OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('user_id')::uuid)) AS allowed
FROM events e JOIN event_occurrences d ON d.event_id = e.id AND d.id = sqlc.arg('date_id')::uuid
WHERE e.id = sqlc.arg('event_id')::uuid;

-- name: Roster :many
-- Every ticket for a date, or those changed since the phone last synced,
-- for checking in without a network.
SELECT k.id, k.code, k.barcode_version, k.status, k.used_at, k.updated_at, t.name AS tier_name,
    COALESCE(NULLIF(k.attendee_name, ''), h.full_name)::text AS name
FROM tickets k
JOIN ticket_tiers t ON t.id = k.tier_id
JOIN users h ON h.id = k.holder_id
WHERE k.date_id = sqlc.arg('date_id') AND (sqlc.narg('since')::timestamptz IS NULL OR k.updated_at > sqlc.narg('since')::timestamptz)
ORDER BY k.updated_at, k.id
LIMIT 50000;

-- name: DoorCounts :one
SELECT count(*) FILTER (WHERE status IN ('valid', 'used'))::integer AS tickets,
    count(*) FILTER (WHERE status = 'used')::integer AS checked_in
FROM tickets WHERE date_id = $1;

-- name: RegisterDevice :one
INSERT INTO check_in_devices (event_id, user_id, name) VALUES ($1, $2, $3)
RETURNING id, name, created_at;

-- name: ListDevices :many
SELECT d.id, d.name, d.created_at, d.last_seen_at, d.revoked_at, u.id AS user_id, u.full_name AS user_name,
    (SELECT count(*) FROM check_in_scans c WHERE c.device_id = d.id AND c.outcome = 'admitted')::integer AS admitted
FROM check_in_devices d JOIN users u ON u.id = d.user_id
WHERE d.event_id = $1
ORDER BY d.created_at;

-- name: RevokeDevice :execrows
-- The organizer can revoke any of the event's phones; staff only their own.
UPDATE check_in_devices d SET revoked_at = now()
FROM events e
WHERE d.id = sqlc.arg('device_id') AND d.event_id = e.id AND e.id = sqlc.arg('event_id') AND d.revoked_at IS NULL
  AND (e.organizer_id = sqlc.arg('user_id')::uuid OR d.user_id = sqlc.arg('user_id')::uuid);

-- name: UseDevice :one
-- A phone uploading scans: it must be this event's, belong to this person,
-- and not be revoked; and the person must still be on the door.
UPDATE check_in_devices d SET last_seen_at = now()
FROM events e
WHERE d.id = sqlc.arg('device_id') AND d.event_id = sqlc.arg('event_id') AND d.user_id = sqlc.arg('user_id')
  AND d.revoked_at IS NULL AND e.id = d.event_id
  AND (e.organizer_id = d.user_id OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = d.user_id))
RETURNING d.id;

-- name: ApplyScans :many
-- Everything a door phone scanned while offline, in one statement. Scans it
-- already uploaded are answered from the record, so uploading the same
-- batch again changes nothing. Each new scan admits its ticket if the
-- ticket is still valid for this date, version and window (judged at the
-- time it was scanned); otherwise it is recorded as a duplicate (already
-- in) or rejected, with the reason. A scan is a barcode (its ticket and
-- version) or a code typed in at the door (the ticket with that code on
-- this date, at its current version, as checking in by code online).
WITH input AS (
    SELECT j->>'client_scan_id' AS client_scan_id,
        COALESCE((j->>'ticket_id')::uuid,
                 (SELECT t.id FROM tickets t WHERE t.date_id = sqlc.arg('date_id')::uuid AND t.code = j->>'code')) AS ticket_id,
        COALESCE((j->>'version')::integer,
                 (SELECT t.barcode_version FROM tickets t WHERE t.date_id = sqlc.arg('date_id')::uuid AND t.code = j->>'code')) AS version,
        (j->>'scanned_at')::timestamptz AS scanned_at
    FROM jsonb_array_elements(sqlc.arg('scans')::jsonb) AS j
), fresh AS (
    SELECT i.* FROM input i
    WHERE NOT EXISTS (SELECT 1 FROM check_in_scans c WHERE c.device_id = sqlc.arg('device_id')::uuid AND c.client_scan_id = i.client_scan_id)
), admitted AS (
    UPDATE tickets k SET status = 'used', used_at = f.scanned_at, used_by = sqlc.arg('user_id')::uuid, used_device_id = sqlc.arg('device_id')::uuid
    FROM fresh f, event_occurrences d, events e
    WHERE k.id = f.ticket_id AND k.date_id = sqlc.arg('date_id')::uuid AND k.status = 'valid' AND k.barcode_version = f.version
      AND d.id = k.date_id AND d.status = 'scheduled' AND e.id = d.event_id
      -- The date must be the device's event's: a phone registered to one
      -- event can't spend another event's tickets.
      AND e.id = sqlc.arg('event_id')::uuid
      AND f.scanned_at >= d.starts_at - make_interval(mins => e.door_opens_minutes) AND f.scanned_at <= d.ends_at + sqlc.arg('late')::interval
    RETURNING k.id
), first_scans AS (
    -- If one batch scanned the same ticket twice, the earliest scan is the one that let them in.
    SELECT DISTINCT ON (f.ticket_id) f.client_scan_id FROM fresh f JOIN admitted a ON a.id = f.ticket_id
    ORDER BY f.ticket_id, f.scanned_at, f.client_scan_id
), classified AS (
    SELECT f.client_scan_id, k.id AS ticket_id, f.scanned_at,
        CASE WHEN f.client_scan_id IN (SELECT client_scan_id FROM first_scans) THEN 'admitted'
             WHEN k.status = 'used' OR k.id IN (SELECT id FROM admitted) THEN 'duplicate'
             ELSE 'rejected' END AS outcome,
        CASE WHEN k.id IS NULL THEN 'unknown_ticket'
             WHEN k.date_id <> sqlc.arg('date_id')::uuid THEN 'wrong_date'
             WHEN f.client_scan_id IN (SELECT client_scan_id FROM first_scans) THEN ''
             WHEN k.status = 'used' OR k.id IN (SELECT id FROM admitted) THEN 'already_in'
             WHEN k.status IN ('refunded', 'cancelled') THEN 'not_valid'
             WHEN k.barcode_version <> f.version THEN 'old_barcode'
             ELSE 'outside_window' END AS reason
    FROM fresh f LEFT JOIN tickets k ON k.id = f.ticket_id
), recorded AS (
    INSERT INTO check_in_scans (device_id, client_scan_id, ticket_id, date_id, scanned_at, outcome, reason)
    SELECT sqlc.arg('device_id')::uuid, c.client_scan_id, c.ticket_id, sqlc.arg('date_id')::uuid, c.scanned_at, c.outcome, c.reason
    FROM classified c
    RETURNING client_scan_id, ticket_id, outcome, reason
)
SELECT r.client_scan_id, r.ticket_id, r.outcome, r.reason FROM recorded r
UNION ALL
SELECT c.client_scan_id, c.ticket_id, c.outcome, c.reason FROM check_in_scans c
WHERE c.device_id = sqlc.arg('device_id')::uuid AND c.client_scan_id IN (SELECT i.client_scan_id FROM input i)
  AND c.client_scan_id NOT IN (SELECT f.client_scan_id FROM fresh f);

-- name: DoorConflicts :many
-- Scans that didn't let anyone in, newest first, for the organizer to look over.
SELECT c.client_scan_id, c.scanned_at, c.received_at, c.outcome, c.reason, dv.name AS device_name,
    k.code, COALESCE(NULLIF(k.attendee_name, ''), h.full_name, '')::text AS name, k.used_at
FROM check_in_scans c
JOIN check_in_devices dv ON dv.id = c.device_id
LEFT JOIN tickets k ON k.id = c.ticket_id
LEFT JOIN users h ON h.id = k.holder_id
WHERE c.date_id = $1 AND c.outcome <> 'admitted'
ORDER BY c.received_at DESC
LIMIT 500;

-- name: ReportTicketLocation :execrows
-- The holder's phone says where it is. Only for the holder's own valid
-- ticket, from when its door opens until it closes.
INSERT INTO ticket_locations (ticket_id, latitude, longitude, accuracy_m)
SELECT k.id, sqlc.arg('latitude')::float8, sqlc.arg('longitude')::float8, sqlc.arg('accuracy_m')::integer
FROM tickets k
JOIN event_occurrences d ON d.id = k.date_id AND d.status = 'scheduled'
JOIN events e ON e.id = k.event_id
WHERE k.id = sqlc.arg('ticket_id')::uuid AND k.holder_id = sqlc.arg('holder_id')::uuid AND k.status = 'valid'
  AND now() >= d.starts_at - make_interval(mins => e.door_opens_minutes) - interval '2 hours'
  AND now() <= d.ends_at + sqlc.arg('late')::interval
ON CONFLICT (ticket_id) DO UPDATE SET latitude = excluded.latitude, longitude = excluded.longitude,
    accuracy_m = excluded.accuracy_m, reported_at = now();
