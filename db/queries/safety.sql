-- Emergency reporting. Reporters are people checked in at a date that's on
-- now; managers are the event's host and its door staff. Every manager read
-- checks that in the same statement, so a stranger learns nothing, not even
-- whether an emergency exists.

-- name: ReporterAtEvent :one
-- The reporter's checked-in ticket for a date of this event that's on right
-- now (from when doors open until it ends), with the event's settings and
-- how far the reporter is from the venue.
SELECT e.id AS event_id, e.status, e.emergency_reports, e.geofence_radius_m,
    d.id AS date_id, k.id AS ticket_id,
    ST_Distance(e.location, ST_SetSRID(ST_MakePoint(sqlc.arg('longitude')::float8, sqlc.arg('latitude')::float8), 4326)::geography)::float8 AS distance_m
FROM tickets k
JOIN event_occurrences d ON d.id = k.date_id
JOIN events e ON e.id = k.event_id
WHERE k.event_id = sqlc.arg('event_id') AND k.holder_id = sqlc.arg('user_id') AND k.status = 'used'
  AND d.status = 'scheduled' AND e.status = 'published'
  AND d.starts_at - make_interval(mins => e.door_opens_minutes) <= now() AND d.ends_at > now()
ORDER BY d.starts_at DESC
LIMIT 1;

-- name: FileReport :one
-- Joins the date's open emergency (starting one if there's none) and files
-- the person's report on it, or updates theirs. Starting or joining takes
-- the emergency's row lock, so reports arriving together are scored one
-- after another.
WITH open AS (
    INSERT INTO emergencies (event_id, date_id, category)
    VALUES (sqlc.arg('event_id'), sqlc.arg('date_id'), sqlc.arg('category'))
    ON CONFLICT (date_id) WHERE status <> 'resolved' DO UPDATE SET updated_at = now()
    RETURNING id
), filed AS (
    INSERT INTO emergency_reports (emergency_id, user_id, ticket_id, category, description, latitude, longitude, accuracy_m)
    SELECT o.id, sqlc.arg('user_id'), sqlc.arg('ticket_id'), sqlc.arg('category'), sqlc.arg('description'),
        sqlc.arg('latitude'), sqlc.arg('longitude'), sqlc.arg('accuracy_m')
    FROM open o
    ON CONFLICT (emergency_id, user_id) DO UPDATE SET
        category = EXCLUDED.category, description = EXCLUDED.description, ticket_id = EXCLUDED.ticket_id,
        latitude = EXCLUDED.latitude, longitude = EXCLUDED.longitude, accuracy_m = EXCLUDED.accuracy_m, updated_at = now()
    RETURNING emergency_id
)
SELECT emergency_id FROM filed;

-- name: EmergencyForScoring :one
-- An open emergency, locked, with its event's settings and every report.
SELECT m.id, m.event_id, m.date_id, m.status, m.category, m.detected_at, m.alerted_at,
    e.name AS event_name, e.emergency_threshold, e.emergency_auto_alerts,
    -- After a false alarm on a date, alerts there are sent by people only.
    EXISTS (SELECT 1 FROM emergencies x WHERE x.date_id = m.date_id AND x.false_alarm) AS false_alarm_earlier,
    COALESCE((SELECT jsonb_agg(jsonb_build_object(
                'userId', r.user_id, 'category', r.category, 'latitude', r.latitude, 'longitude', r.longitude,
                'createdAt', r.created_at, 'updatedAt', r.updated_at))
              FROM emergency_reports r WHERE r.emergency_id = m.id), '[]')::jsonb AS reports
FROM emergencies m
JOIN events e ON e.id = m.event_id
WHERE m.id = sqlc.arg('id') AND m.status <> 'resolved'
FOR UPDATE OF m;

-- name: ScoreEmergency :one
-- Stores a new score, and when this score sends the alert, writes it for
-- the job to send. Returns the alert's id, or '' when there's none.
WITH scored AS (
    UPDATE emergencies u SET
        confidence = sqlc.arg('confidence'), category = sqlc.arg('category'),
        report_count = sqlc.arg('report_count'), reports_per_min = sqlc.arg('reports_per_min'),
        centroid_lat = sqlc.narg('centroid_lat'), centroid_lng = sqlc.narg('centroid_lng'),
        status = sqlc.arg('status'),
        detected_at = COALESCE(u.detected_at, sqlc.narg('detected_at')::timestamptz),
        alerted_at = COALESCE(u.alerted_at, sqlc.narg('alerted_at')::timestamptz),
        updated_at = now()
    WHERE u.id = sqlc.arg('id') AND u.status <> 'resolved'
    RETURNING u.id
), alert AS (
    INSERT INTO emergency_broadcasts (emergency_id, kind, body)
    SELECT s.id, 'alert', sqlc.arg('body') FROM scored s WHERE sqlc.arg('alert')::boolean
    RETURNING id
)
SELECT COALESCE((SELECT id::text FROM alert), '')::text AS broadcast_id;

-- name: OpenEmergencies :many
-- Open emergencies to score again as their reports age.
SELECT id FROM emergencies WHERE status <> 'resolved' ORDER BY updated_at LIMIT 200;

-- name: ResolveEnded :execrows
-- Closes what's still open once its date is over.
UPDATE emergencies m SET status = 'resolved', resolved_at = now(), updated_at = now(),
    resolution_note = 'Closed when the date ended.'
FROM event_occurrences d
WHERE d.id = m.date_id AND m.status <> 'resolved' AND (d.ends_at < now() OR d.status <> 'scheduled');

-- name: UnsentBroadcasts :many
-- Messages to the crowd still waiting, oldest first: the safety net behind
-- the job that sends each one as it's written.
SELECT id FROM emergency_broadcasts
WHERE sent_at IS NULL AND created_at < sqlc.arg('written_before')::timestamptz
ORDER BY created_at LIMIT 50;

-- name: ClaimBroadcast :one
-- Marks a message as sent, once, and returns what to send.
UPDATE emergency_broadcasts b SET sent_at = now()
FROM emergencies m, events e
WHERE b.id = sqlc.arg('id') AND b.sent_at IS NULL AND m.id = b.emergency_id AND e.id = m.event_id
RETURNING b.id, b.kind, b.body, m.id AS emergency_id, m.event_id, m.date_id, m.category, e.name AS event_name, e.organizer_id;

-- name: BroadcastRecipients :many
-- Everyone at the date: each person whose ticket was scanned, the host and
-- the door staff.
SELECT k.holder_id AS user_id FROM tickets k WHERE k.date_id = sqlc.arg('date_id') AND k.status = 'used'
UNION
SELECT e.organizer_id FROM events e WHERE e.id = sqlc.arg('event_id')
UNION
SELECT s.user_id FROM event_staff s WHERE s.event_id = sqlc.arg('event_id');

-- name: SetBroadcastRecipients :exec
UPDATE emergency_broadcasts SET recipient_count = sqlc.arg('recipient_count') WHERE id = sqlc.arg('id');

-- name: AddBroadcast :one
-- A message from the host or a door person to everyone at the date. The
-- first one also marks the emergency as alerted, for when automatic alerts
-- are off or the score hasn't got there.
WITH target AS (
    SELECT m.id, m.event_id FROM emergencies m
    JOIN events e ON e.id = m.event_id
    WHERE m.id = sqlc.arg('emergency_id') AND m.event_id = sqlc.arg('event_id')
      AND (e.organizer_id = sqlc.arg('sender_id')::uuid
           OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('sender_id')::uuid))
), marked AS (
    UPDATE emergencies m SET status = 'alerted', alerted_at = now(), updated_at = now()
    FROM target t WHERE m.id = t.id AND m.status IN ('monitoring', 'detected')
    RETURNING m.id
)
INSERT INTO emergency_broadcasts (emergency_id, kind, body, sent_by)
SELECT t.id, CASE WHEN EXISTS (SELECT 1 FROM marked) THEN 'alert' ELSE 'update' END,
    sqlc.arg('body'), sqlc.arg('sender_id')
FROM target t
RETURNING id, kind, sent_by;

-- name: ResolveEmergency :one
UPDATE emergencies m SET status = 'resolved', resolved_at = now(), resolved_by = sqlc.arg('manager_id')::uuid,
    false_alarm = sqlc.arg('false_alarm'), resolution_note = sqlc.arg('note'), updated_at = now()
FROM events e
WHERE m.id = sqlc.arg('emergency_id') AND m.event_id = sqlc.arg('event_id') AND e.id = m.event_id AND m.status <> 'resolved'
  AND (e.organizer_id = sqlc.arg('manager_id')::uuid
       OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('manager_id')::uuid))
RETURNING m.id, m.status, m.resolved_at;

-- name: ManagerView :one
-- Whether the viewer runs this event (host or door staff), its safety
-- settings, and its emergencies, newest first.
SELECT e.id, e.name, (e.organizer_id = sqlc.arg('viewer_id')::uuid) AS is_host,
    e.emergency_reports, e.emergency_auto_alerts, e.emergency_threshold, e.geofence_radius_m, e.latitude, e.longitude,
    COALESCE((SELECT jsonb_agg(jsonb_build_object(
                'id', m.id, 'dateId', m.date_id, 'category', m.category, 'status', m.status, 'confidence', m.confidence,
                'reportCount', m.report_count, 'reportsPerMinute', m.reports_per_min,
                'detectedAt', m.detected_at, 'alertedAt', m.alerted_at, 'resolvedAt', m.resolved_at,
                'falseAlarm', m.false_alarm, 'createdAt', m.created_at) ORDER BY m.created_at DESC)
              FROM (SELECT * FROM emergencies x WHERE x.event_id = e.id ORDER BY x.created_at DESC LIMIT 100) m), '[]')::jsonb AS emergencies
FROM events e
WHERE e.id = sqlc.arg('event_id')
  AND (e.organizer_id = sqlc.arg('viewer_id')::uuid
       OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('viewer_id')::uuid));

-- name: EmergencyDetail :one
-- One emergency for a manager: its reports with who sent them, and what
-- the crowd has been told.
SELECT m.id, m.event_id, m.date_id, m.category, m.status, m.confidence, m.report_count, m.reports_per_min,
    m.centroid_lat, m.centroid_lng, m.detected_at, m.alerted_at, m.resolved_at, m.false_alarm, m.resolution_note, m.created_at,
    e.latitude, e.longitude, e.geofence_radius_m,
    COALESCE((SELECT jsonb_agg(jsonb_build_object(
                'userId', u.id, 'fullName', u.full_name, 'handle', u.handle, 'avatarUrl', u.avatar_url,
                'category', r.category, 'description', r.description, 'latitude', r.latitude, 'longitude', r.longitude,
                'accuracyM', r.accuracy_m, 'createdAt', r.created_at, 'updatedAt', r.updated_at) ORDER BY r.updated_at DESC)
              FROM emergency_reports r JOIN users u ON u.id = r.user_id WHERE r.emergency_id = m.id), '[]')::jsonb AS reports,
    COALESCE((SELECT jsonb_agg(jsonb_build_object(
                'id', b.id, 'kind', b.kind, 'body', b.body, 'sentBy', b.sent_by,
                'createdAt', b.created_at, 'sentAt', b.sent_at, 'recipientCount', b.recipient_count) ORDER BY b.created_at)
              FROM emergency_broadcasts b WHERE b.emergency_id = m.id), '[]')::jsonb AS broadcasts
FROM emergencies m
JOIN events e ON e.id = m.event_id
WHERE m.id = sqlc.arg('emergency_id') AND m.event_id = sqlc.arg('event_id')
  AND (e.organizer_id = sqlc.arg('viewer_id')::uuid
       OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('viewer_id')::uuid));

-- name: UpdateSafetySettings :one
-- The host's settings. Door staff run emergencies but can't change these.
UPDATE events SET
    emergency_reports     = COALESCE(sqlc.narg('reports_enabled')::boolean, emergency_reports),
    emergency_auto_alerts = COALESCE(sqlc.narg('auto_alerts')::boolean, emergency_auto_alerts),
    emergency_threshold   = COALESCE(sqlc.narg('threshold')::smallint, emergency_threshold),
    updated_at = now()
WHERE id = sqlc.arg('event_id') AND organizer_id = sqlc.arg('host_id')
RETURNING emergency_reports, emergency_auto_alerts, emergency_threshold;

-- name: ActiveAlert :one
-- What someone at the event sees: the alerted emergency at a date they're
-- at, and the latest word to the crowd. Nothing before the crowd is alerted.
SELECT m.id, m.date_id, m.category, m.alerted_at, e.name AS event_name, b.kind, b.body, b.created_at AS said_at
FROM emergencies m
JOIN events e ON e.id = m.event_id
JOIN LATERAL (SELECT x.kind, x.body, x.created_at FROM emergency_broadcasts x
              WHERE x.emergency_id = m.id ORDER BY x.created_at DESC LIMIT 1) b ON true
WHERE m.event_id = sqlc.arg('event_id') AND m.status = 'alerted'
  AND (EXISTS (SELECT 1 FROM tickets k WHERE k.date_id = m.date_id AND k.holder_id = sqlc.arg('viewer_id')::uuid AND k.status IN ('valid', 'used'))
       OR e.organizer_id = sqlc.arg('viewer_id')::uuid
       OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('viewer_id')::uuid))
ORDER BY m.alerted_at DESC
LIMIT 1;

-- name: MayManage :one
-- For the realtime socket: may this person follow the event's safety feed?
SELECT EXISTS (
    SELECT 1 FROM events e WHERE e.id = sqlc.arg('event_id')
      AND (e.organizer_id = sqlc.arg('viewer_id')::uuid
           OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = sqlc.arg('viewer_id')::uuid))) AS allowed;
