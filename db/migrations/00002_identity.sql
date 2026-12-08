-- +goose Up

CREATE TABLE users (
    id                      uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email                   citext      NOT NULL UNIQUE,
    full_name               text        NOT NULL CHECK (char_length(full_name) BETWEEN 1 AND 120),
    -- The public @name. Unique when set; chosen during onboarding.
    handle                  citext      UNIQUE CHECK (handle IS NULL OR char_length(handle) BETWEEN 3 AND 24),
    avatar_url              text        NOT NULL DEFAULT '',
    bio                     text        NOT NULL DEFAULT '' CHECK (char_length(bio) <= 280),
    title                   text        NOT NULL DEFAULT '' CHECK (char_length(title) <= 80),
    -- The city Home and Discover open on.
    city                    text        NOT NULL DEFAULT '' CHECK (char_length(city) <= 80),
    -- Encrypted with the field key (internal/secure); never stored in the clear.
    phone_encrypted         text,
    marketing_opt_in        boolean     NOT NULL DEFAULT false,
    terms_accepted_at       timestamptz,
    onboarding_completed_at timestamptz,
    is_admin                boolean     NOT NULL DEFAULT false,
    last_sign_in_at         timestamptz,
    -- Set when the person asks to leave; the row is erased after purge_after.
    deleted_at              timestamptz,
    purge_after             timestamptz,
    created_at              timestamptz NOT NULL DEFAULT now(),
    updated_at              timestamptz NOT NULL DEFAULT now()
);

-- Name search for "find people".
CREATE INDEX users_full_name_trgm_idx ON users USING gin (full_name gin_trgm_ops) WHERE deleted_at IS NULL;

-- One row per signed-in device. The refresh token itself is never stored,
-- only its hash, so a copy of this table signs nobody in.
CREATE TABLE sessions (
    id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id               uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    refresh_hash          text        NOT NULL UNIQUE,
    -- The token this one replaced. Seeing it again after the grace period
    -- means a stolen token is in use, and the session is ended.
    previous_refresh_hash text        UNIQUE,
    rotated_at            timestamptz,
    device_name           text        NOT NULL DEFAULT '' CHECK (char_length(device_name) <= 80),
    platform              text        NOT NULL DEFAULT 'unknown' CHECK (platform IN ('ios', 'android', 'web', 'unknown')),
    app_version           text        NOT NULL DEFAULT '' CHECK (char_length(app_version) <= 32),
    user_agent            text        NOT NULL DEFAULT '' CHECK (char_length(user_agent) <= 300),
    last_ip               inet,
    created_at            timestamptz NOT NULL DEFAULT now(),
    last_used_at          timestamptz NOT NULL DEFAULT now(),
    expires_at            timestamptz NOT NULL,
    revoked_at            timestamptz,
    revoked_reason        text
);

CREATE INDEX sessions_user_active_idx ON sessions (user_id, last_used_at DESC) WHERE revoked_at IS NULL;

-- One live code per inbox and purpose. A sign-in code can't be used to
-- change an email or delete an account.
CREATE TABLE email_codes (
    email             citext      NOT NULL,
    purpose           text        NOT NULL CHECK (purpose IN ('sign_in', 'email_change', 'account_delete')),
    code_hash         text        NOT NULL,
    expires_at        timestamptz NOT NULL,
    attempts          integer     NOT NULL DEFAULT 0,
    last_sent_at      timestamptz NOT NULL,
    window_started_at timestamptz NOT NULL,
    sends_in_window   integer     NOT NULL DEFAULT 1,
    PRIMARY KEY (email, purpose)
);

-- +goose Down
DROP TABLE email_codes;
DROP TABLE sessions;
DROP TABLE users;
