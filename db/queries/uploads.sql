-- name: CreateUpload :one
INSERT INTO uploads (user_id, purpose, resource_type, public_id, expires_at)
VALUES (sqlc.arg('user_id'), sqlc.arg('purpose'), sqlc.arg('resource_type'), sqlc.arg('public_id'), sqlc.arg('expires_at'))
RETURNING id;

-- name: UploadsToUse :many
-- The person's own uploads for this purpose, not used yet, made in the
-- last day.
SELECT id, resource_type, public_id
FROM uploads
WHERE id = ANY (sqlc.arg('ids')::uuid[]) AND user_id = sqlc.arg('user_id')::uuid AND purpose = sqlc.arg('purpose')::text
  AND used_at IS NULL AND created_at > now() - interval '1 day';

-- name: ClaimUploads :execrows
-- Marks checked uploads used, once (a second post can't reuse them), and
-- keeps what the check found.
UPDATE uploads u SET used_at = now(), checked_at = now(),
    secure_url = c.secure_url, format = c.format, bytes = c.bytes,
    width = c.width, height = c.height, duration_ms = c.duration_ms
FROM jsonb_to_recordset(sqlc.arg('checked')::jsonb)
    AS c (id uuid, secure_url text, format text, bytes bigint, width integer, height integer, duration_ms integer)
WHERE u.id = c.id AND u.user_id = sqlc.arg('user_id')::uuid AND u.used_at IS NULL;

-- name: DeleteStaleUploads :execrows
-- Permissions never used. A post file that was sent goes in the trash.
-- Profile and event pictures are used by address, never claimed, so their
-- files stay: only the permission goes.
WITH stale AS (
    DELETE FROM uploads WHERE used_at IS NULL AND created_at < now() - interval '2 days'
    RETURNING public_id, resource_type, purpose
)
INSERT INTO cloudinary_trash (public_id, resource_type)
SELECT public_id, resource_type FROM stale WHERE purpose = 'post_media'
ON CONFLICT (public_id) DO NOTHING;

-- name: TrashUpload :exec
-- A file that failed its check: the permission is spent and the file goes.
WITH spent AS (
    DELETE FROM uploads WHERE id = sqlc.arg('id')::uuid AND user_id = sqlc.arg('user_id')::uuid AND used_at IS NULL
    RETURNING public_id, resource_type
)
INSERT INTO cloudinary_trash (public_id, resource_type)
SELECT public_id, resource_type FROM spent
ON CONFLICT (public_id) DO NOTHING;

-- name: TrashBatch :many
-- Files to delete next, a batch of one kind at a time, oldest first. Each
-- try is counted; after many failures a file is left for a person to look at.
UPDATE cloudinary_trash t SET attempts = t.attempts + 1
WHERE t.public_id IN (
    SELECT x.public_id FROM cloudinary_trash x
    WHERE x.resource_type = sqlc.arg('resource_type')::text AND x.attempts < 10
    ORDER BY x.created_at LIMIT 100
    FOR UPDATE SKIP LOCKED)
RETURNING t.public_id;

-- name: EmptyTrash :exec
DELETE FROM cloudinary_trash WHERE public_id = ANY (sqlc.arg('public_ids')::text[]);
