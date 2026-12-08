-- +goose Up

-- citext: case-insensitive emails and handles without lower() on every query.
-- pg_trgm: fast "contains" search on event and venue names.
-- postgis: indexed "events near me" and the map.
CREATE EXTENSION IF NOT EXISTS citext;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS postgis;

-- Who did what, for sign-ins, money movements and admin actions.
-- Never holds tokens, codes, passwords or card data.
CREATE TABLE audit_log (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at   timestamptz NOT NULL DEFAULT now(),
    actor_id      uuid,
    action        text        NOT NULL,
    subject_type  text,
    subject_id    text,
    ip            inet,
    request_id    text,
    metadata      jsonb       NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX audit_log_actor_idx   ON audit_log (actor_id, occurred_at DESC);
CREATE INDEX audit_log_subject_idx ON audit_log (subject_type, subject_id, occurred_at DESC);
CREATE INDEX audit_log_action_idx  ON audit_log (action, occurred_at DESC);

-- Append-only: a row, once written, can't be changed or removed, even by the
-- application's own database user.
-- +goose StatementBegin
CREATE FUNCTION audit_log_is_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'audit_log is append-only';
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER audit_log_no_update_or_delete
    BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_is_append_only();

CREATE TRIGGER audit_log_no_truncate
    BEFORE TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION audit_log_is_append_only();

-- +goose Down
DROP TABLE audit_log;
DROP FUNCTION audit_log_is_append_only();
