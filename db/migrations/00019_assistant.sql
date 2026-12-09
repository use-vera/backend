-- +goose Up

-- What Vera's assistant may use for one person, and today's message count
-- for the daily limit. No row means the defaults. Each switch is a row on
-- "what Vera can see"; turning one off keeps that signal out of her next
-- reply.
CREATE TABLE assistant_settings (
    user_id            uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    enabled            boolean     NOT NULL DEFAULT true,
    sees_location      boolean     NOT NULL DEFAULT true,
    sees_weather       boolean     NOT NULL DEFAULT true,
    sees_following     boolean     NOT NULL DEFAULT true,
    -- The phone reads the calendar and sends only busy times, which are
    -- never stored.
    sees_calendar      boolean     NOT NULL DEFAULT false,
    sees_budget        boolean     NOT NULL DEFAULT false,
    weekly_budget_kobo bigint      CHECK (weekly_budget_kobo BETWEEN 0 AND 100000000000),
    -- Messages sent on usage_day (a Lagos date).
    usage_day          date,
    usage_count        integer     NOT NULL DEFAULT 0 CHECK (usage_count >= 0),
    updated_at         timestamptz NOT NULL DEFAULT now()
);

-- One line of someone's conversation with the assistant. Picks are the
-- event cards under a reply, as they were when she gave it, so old replies
-- still read right after an event changes.
CREATE TABLE assistant_messages (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role       text        NOT NULL CHECK (role IN ('user', 'assistant')),
    content    text        NOT NULL CHECK (char_length(content) <= 4000),
    picks      jsonb       NOT NULL DEFAULT '[]',
    -- What she used for the reply: "Near you", "Dry till 11pm", "₦18,000 left".
    inputs     text[]      NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX assistant_messages_user_idx ON assistant_messages (user_id, created_at DESC, id DESC);

-- +goose Down
DROP TABLE assistant_messages;
DROP TABLE assistant_settings;
