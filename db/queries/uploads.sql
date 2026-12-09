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
-- Permissions never used. (The files, if any were sent, stay in Cloudinary.)
DELETE FROM uploads WHERE used_at IS NULL AND created_at < now() - interval '2 days';
