-- +goose Up

-- Settings live on the user row: /v2/me returns them with the profile in
-- one query, and a public profile needs share_activity to decide what to show.
ALTER TABLE users
    ADD COLUMN theme             text    NOT NULL DEFAULT 'system' CHECK (theme IN ('system', 'light', 'dark')),
    ADD COLUMN weekly_digest     boolean NOT NULL DEFAULT true,
    -- Whether followers can see the events this person is going to and has been to.
    ADD COLUMN share_activity    boolean NOT NULL DEFAULT true,
    -- Category slugs picked in onboarding. Checked against the categories
    -- table once it exists (events milestone).
    ADD COLUMN preferred_categories text[] NOT NULL DEFAULT '{}' CHECK (cardinality(preferred_categories) <= 20),
    -- Push switches, one per topic. Turning one off stops the push; the
    -- notification still lands in the inbox.
    ADD COLUMN push_reminders    boolean NOT NULL DEFAULT true,
    ADD COLUMN push_resale       boolean NOT NULL DEFAULT true,
    ADD COLUMN push_event_chat   boolean NOT NULL DEFAULT true,
    ADD COLUMN push_social       boolean NOT NULL DEFAULT true,
    ADD COLUMN push_watches      boolean NOT NULL DEFAULT true,
    -- A new sign-in email waiting on its emailed code.
    ADD COLUMN pending_email     citext,
    -- Kept by triggers on follows, so no profile ever counts rows.
    ADD COLUMN followers_count   integer NOT NULL DEFAULT 0 CHECK (followers_count >= 0),
    ADD COLUMN following_count   integer NOT NULL DEFAULT 0 CHECK (following_count >= 0);

-- "Find people" matches handles as well as names.
CREATE INDEX users_handle_trgm_idx ON users USING gin (handle gin_trgm_ops) WHERE deleted_at IS NULL AND handle IS NOT NULL;

CREATE TABLE follows (
    follower_id  uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    following_id uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (follower_id, following_id),
    CHECK (follower_id <> following_id)
);

-- Followers lists, newest first. The primary key serves "following".
CREATE INDEX follows_following_idx ON follows (following_id, created_at DESC);
CREATE INDEX follows_follower_recent_idx ON follows (follower_id, created_at DESC);

-- +goose StatementBegin
CREATE FUNCTION follows_keep_counts() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        UPDATE users SET following_count = following_count + 1 WHERE id = NEW.follower_id;
        UPDATE users SET followers_count = followers_count + 1 WHERE id = NEW.following_id;
        RETURN NEW;
    END IF;
    UPDATE users SET following_count = greatest(following_count - 1, 0) WHERE id = OLD.follower_id;
    UPDATE users SET followers_count = greatest(followers_count - 1, 0) WHERE id = OLD.following_id;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER follows_counts
    AFTER INSERT OR DELETE ON follows
    FOR EACH ROW EXECUTE FUNCTION follows_keep_counts();

-- One person blocking another. Either direction keeps them apart: no
-- following, and the blocked person can't open the blocker's profile.
-- The blocked person isn't told.
CREATE TABLE blocks (
    blocker_id uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    blocked_id uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (blocker_id, blocked_id),
    CHECK (blocker_id <> blocked_id)
);

CREATE INDEX blocks_blocked_idx ON blocks (blocked_id);

-- A push token belongs to the session on the device that registered it, so
-- signing out (or a stolen session being ended) stops pushes to that phone.
-- The token is stored sealed; its hash keeps one session per device token.
ALTER TABLE sessions
    ADD COLUMN push_token_encrypted text,
    ADD COLUMN push_token_hash      text UNIQUE,
    ADD COLUMN push_registered_at   timestamptz;

-- +goose Down
ALTER TABLE sessions DROP COLUMN push_registered_at, DROP COLUMN push_token_hash, DROP COLUMN push_token_encrypted;
DROP TABLE blocks;
DROP TRIGGER follows_counts ON follows;
DROP FUNCTION follows_keep_counts();
DROP TABLE follows;
DROP INDEX users_handle_trgm_idx;
ALTER TABLE users
    DROP COLUMN following_count, DROP COLUMN followers_count, DROP COLUMN pending_email,
    DROP COLUMN push_watches, DROP COLUMN push_social, DROP COLUMN push_event_chat,
    DROP COLUMN push_resale, DROP COLUMN push_reminders, DROP COLUMN preferred_categories,
    DROP COLUMN share_activity, DROP COLUMN weekly_digest, DROP COLUMN theme;
