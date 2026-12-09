-- name: PageForEditor :one
-- The event (enough for starter blocks) and its page, if it has one yet.
SELECT e.organizer_id, e.status AS event_status, e.name, e.description, e.image_url,
    COALESCE(p.slug::text, '')::text AS slug, p.status AS page_status, p.theme, p.blocks, p.seo, p.published_at, p.updated_at,
    ARRAY(SELECT s.slug::text FROM event_page_slugs s
          WHERE s.event_id = e.id AND s.slug IS DISTINCT FROM p.slug ORDER BY s.created_at)::text[] AS previous_slugs
FROM events e
LEFT JOIN event_pages p ON p.event_id = e.id
WHERE e.id = $1
FOR UPDATE OF e;

-- name: ClaimSlug :one
-- Takes an address for an event, or says who already has it. An address
-- an event has used before stays that event's for good.
WITH claimed AS (
    INSERT INTO event_page_slugs (slug, event_id) VALUES (sqlc.arg('slug')::citext, sqlc.arg('event_id')::uuid)
    ON CONFLICT (slug) DO NOTHING
    RETURNING event_id
)
SELECT event_id FROM claimed
UNION ALL
SELECT s.event_id FROM event_page_slugs s WHERE s.slug = sqlc.arg('slug')::citext AND NOT EXISTS (SELECT 1 FROM claimed);

-- name: SlugOwner :one
SELECT event_id FROM event_page_slugs WHERE slug = $1;

-- name: SavePage :one
INSERT INTO event_pages (event_id, slug, theme, blocks, seo)
VALUES (sqlc.arg('event_id'), sqlc.arg('slug'), sqlc.arg('theme'), sqlc.arg('blocks'), sqlc.arg('seo'))
ON CONFLICT (event_id) DO UPDATE SET
    slug = EXCLUDED.slug, theme = EXCLUDED.theme, blocks = EXCLUDED.blocks, seo = EXCLUDED.seo, updated_at = now()
RETURNING status, published_at, updated_at;

-- name: SetPageStatus :execrows
UPDATE event_pages SET
    status = sqlc.arg('status'),
    published_at = CASE WHEN sqlc.arg('status')::text = 'published' THEN now() ELSE published_at END,
    updated_at = now()
WHERE event_id = sqlc.arg('event_id');

-- name: PublicPage :one
-- A page by any address it has answered to.
SELECT s.event_id, p.slug::text AS slug, p.status, p.theme, p.blocks, p.seo, e.organizer_id
FROM event_page_slugs s
JOIN event_pages p ON p.event_id = s.event_id
JOIN events e ON e.id = s.event_id
WHERE s.slug = $1;
