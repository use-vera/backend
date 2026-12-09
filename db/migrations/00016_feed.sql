-- +goose Up

-- A permission to upload one file straight to Cloudinary. The server picks
-- the file's name and allowed formats and signs them; the file can't be
-- swapped later (no overwrite). Cloudinary can't cap a file's size, so
-- before an upload is used the server looks it up and checks it, and keeps
-- what it found here.
CREATE TABLE uploads (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id       uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    purpose       text        NOT NULL CHECK (purpose IN ('post_media')),
    resource_type text        NOT NULL CHECK (resource_type IN ('image', 'video')),
    public_id     text        NOT NULL UNIQUE CHECK (char_length(public_id) BETWEEN 1 AND 255),
    created_at    timestamptz NOT NULL DEFAULT now(),
    -- The signature stops working after this.
    expires_at    timestamptz NOT NULL,
    -- Filled in once the file has been looked up and passed the checks.
    checked_at    timestamptz,
    secure_url    text,
    format        text,
    bytes         bigint      CHECK (bytes >= 0),
    width         integer,
    height        integer,
    duration_ms   integer,
    used_at       timestamptz
);

CREATE INDEX uploads_user_idx ON uploads (user_id, created_at DESC);

-- Whether someone takes part in an event: its host, always; its door staff
-- and anyone holding a valid or used ticket, once it's published. The feed
-- (posting, liking, commenting) is theirs, like the event's chat.
-- +goose StatementBegin
CREATE FUNCTION event_insider(p_event_id uuid, p_user_id uuid) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM events e
        WHERE e.id = p_event_id AND (e.organizer_id = p_user_id OR (e.status <> 'draft' AND (
            EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = p_user_id)
            OR EXISTS (SELECT 1 FROM tickets k WHERE k.event_id = e.id AND k.holder_id = p_user_id AND k.status IN ('valid', 'used'))))))
$$;
-- +goose StatementEnd

-- A post on an event's feed: words, up to six photos or videos, or both.
CREATE TABLE event_posts (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id      uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    author_id     uuid        REFERENCES users (id) ON DELETE SET NULL,
    caption       text        NOT NULL DEFAULT '' CHECK (char_length(caption) <= 800),
    client_id     text        CHECK (char_length(client_id) BETWEEN 1 AND 64),
    like_count    integer     NOT NULL DEFAULT 0 CHECK (like_count >= 0),
    comment_count integer     NOT NULL DEFAULT 0 CHECK (comment_count >= 0),
    created_at    timestamptz NOT NULL DEFAULT now(),
    edited_at     timestamptz
);

CREATE INDEX event_posts_feed_idx ON event_posts (event_id, created_at DESC, id DESC);
CREATE INDEX event_posts_created_idx ON event_posts (created_at);
CREATE INDEX event_posts_author_idx ON event_posts (author_id);
CREATE UNIQUE INDEX event_posts_client_idx ON event_posts (author_id, client_id) WHERE client_id IS NOT NULL;

CREATE TABLE event_post_media (
    post_id     uuid    NOT NULL REFERENCES event_posts (id) ON DELETE CASCADE,
    position    integer NOT NULL CHECK (position BETWEEN 0 AND 5),
    upload_id   uuid    NOT NULL UNIQUE REFERENCES uploads (id),
    kind        text    NOT NULL CHECK (kind IN ('image', 'video')),
    url         text    NOT NULL,
    width       integer,
    height      integer,
    duration_ms integer,
    PRIMARY KEY (post_id, position)
);

CREATE TABLE event_post_likes (
    post_id    uuid        NOT NULL REFERENCES event_posts (id) ON DELETE CASCADE,
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (post_id, user_id)
);

CREATE TABLE event_post_comments (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    post_id    uuid        NOT NULL REFERENCES event_posts (id) ON DELETE CASCADE,
    author_id  uuid        REFERENCES users (id) ON DELETE SET NULL,
    body       text        NOT NULL CHECK (char_length(body) BETWEEN 1 AND 500),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX event_post_comments_post_idx ON event_post_comments (post_id, created_at, id);
CREATE INDEX event_post_comments_author_idx ON event_post_comments (author_id);

-- +goose Down
DROP FUNCTION event_insider(uuid, uuid);
DROP TABLE event_post_comments;
DROP TABLE event_post_likes;
DROP TABLE event_post_media;
DROP TABLE event_posts;
DROP TABLE uploads;
