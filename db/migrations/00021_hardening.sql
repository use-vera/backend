-- +goose Up

-- Together paybacks wait like sales: pending until 24 hours after the date,
-- then available. A refund or chargeback before then comes out of money
-- still held, not money already withdrawn. Paybacks made before this were
-- credited as available, so they count as settled.
ALTER TABLE together_shares ADD COLUMN settled_at timestamptz;
UPDATE together_shares SET settled_at = paid_at WHERE status = 'paid';

-- Files to remove from Cloudinary: uploads that failed their check or were
-- never used, and the photos and videos of posts that are gone. The worker
-- deletes them in batches, so nobody can use Vera's account as free storage
-- and deleted posts don't linger.
CREATE TABLE cloudinary_trash (
    public_id     text        PRIMARY KEY,
    resource_type text        NOT NULL CHECK (resource_type IN ('image', 'video')),
    created_at    timestamptz NOT NULL DEFAULT now(),
    attempts      integer     NOT NULL DEFAULT 0
);

-- However a post goes (deleted, expired, or with its author's account),
-- its files go too.
-- +goose StatementBegin
CREATE FUNCTION trash_post_media() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO cloudinary_trash (public_id, resource_type)
    SELECT u.public_id, u.resource_type FROM uploads u WHERE u.id = OLD.upload_id
    ON CONFLICT (public_id) DO NOTHING;
    DELETE FROM uploads WHERE id = OLD.upload_id;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER event_post_media_trash AFTER DELETE ON event_post_media
    FOR EACH ROW EXECUTE FUNCTION trash_post_media();

-- Changing the sign-in email needs a code from the current address too, so
-- a stolen session can't move the account to someone else's inbox.
ALTER TABLE email_codes DROP CONSTRAINT email_codes_purpose_check;
ALTER TABLE email_codes ADD CONSTRAINT email_codes_purpose_check
    CHECK (purpose IN ('sign_in', 'email_change', 'email_change_current', 'account_delete', 'payout_account'));

-- Which phones each notification has reached. A push job that fails part
-- way is retried, and only the phones it missed get it, so an emergency
-- alert at a big event can't arrive four times.
CREATE TABLE notification_pushes (
    notification_id uuid        NOT NULL REFERENCES notifications (id) ON DELETE CASCADE,
    session_id      uuid        NOT NULL,
    pushed_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (notification_id, session_id)
);

-- +goose Down
DROP TABLE notification_pushes;
DELETE FROM email_codes WHERE purpose = 'email_change_current';
ALTER TABLE email_codes DROP CONSTRAINT email_codes_purpose_check;
ALTER TABLE email_codes ADD CONSTRAINT email_codes_purpose_check
    CHECK (purpose IN ('sign_in', 'email_change', 'account_delete', 'payout_account'));
DROP TRIGGER event_post_media_trash ON event_post_media;
DROP FUNCTION trash_post_media();
DROP TABLE cloudinary_trash;
ALTER TABLE together_shares DROP COLUMN settled_at;
