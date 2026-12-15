-- +goose Up

-- Cards people chose to keep for next time. Paystack holds the card; this
-- is its token for charging it again, sealed with the email it was
-- authorised with (Paystack wants the two together). The rest is only what
-- someone needs to tell their cards apart.
CREATE TABLE saved_cards (
    id            uuid PRIMARY KEY,
    user_id       uuid        NOT NULL REFERENCES users (id),
    -- Paystack's fingerprint of the card: saving it again updates it.
    signature     text        NOT NULL CHECK (char_length(signature) <= 200),
    token_sealed  text        NOT NULL,
    brand         text        NOT NULL DEFAULT '',
    last4         text        NOT NULL CHECK (last4 ~ '^[0-9]{4}$'),
    exp_month     smallint    NOT NULL CHECK (exp_month BETWEEN 1 AND 12),
    exp_year      smallint    NOT NULL CHECK (exp_year BETWEEN 2000 AND 2200),
    bank          text        NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    last_used_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, signature)
);
CREATE INDEX saved_cards_user_idx ON saved_cards (user_id, last_used_at DESC);

-- A payment whose buyer asked for their card to be kept. Written before
-- they go to Paystack, so only a card they said yes to is ever saved, and
-- only for them.
CREATE TABLE card_save_requests (
    reference  text PRIMARY KEY,
    user_id    uuid        NOT NULL REFERENCES users (id),
    email      text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE card_save_requests;
DROP TABLE saved_cards;
