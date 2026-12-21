package identity

import (
	"context"
	"errors"
	"fmt"
	"github.com/use-vera/backend/internal/notify"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/identity/identitydb"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/secure"
)

// What the deletion screen promises: everything personal is gone within this.
const eraseWithinDays = 30

// ---- preferences ----

// PreferencesPatch holds only the settings the caller sent.
type PreferencesPatch struct {
	Theme               *string
	WeeklyDigest        *bool
	ShareActivity       *bool
	MarketingOptIn      *bool
	PreferredCategories []string // nil leaves them alone; empty clears them
	PushReminders       *bool
	PushResale          *bool
	PushEventChat       *bool
	PushSocial          *bool
	PushWatches         *bool
	PushHosts           *bool
}

func (s *Service) UpdatePreferences(ctx context.Context, principal auth.Principal, patch PreferencesPatch) (Profile, error) {
	user, err := s.queries.UpdatePreferences(ctx, identitydb.UpdatePreferencesParams{
		ID: principal.UserID, Theme: patch.Theme, WeeklyDigest: patch.WeeklyDigest,
		ShareActivity: patch.ShareActivity, MarketingOptIn: patch.MarketingOptIn,
		PreferredCategories: patch.PreferredCategories,
		PushReminders:       patch.PushReminders, PushResale: patch.PushResale, PushEventChat: patch.PushEventChat,
		PushSocial: patch.PushSocial, PushWatches: patch.PushWatches, PushHosts: patch.PushHosts,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, errSession
	}
	if err != nil {
		return Profile{}, fmt.Errorf("identity: updating preferences: %w", err)
	}
	return s.profileOf(user)
}

// ---- onboarding ----

// CompleteOnboarding marks onboarding finished. A handle is the one thing it
// can't finish without, so that is checked here rather than trusted from the
// app. Finishing twice is not an error; the welcome email goes once.
func (s *Service) CompleteOnboarding(ctx context.Context, principal auth.Principal) (Profile, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Profile{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	user, err := queries.CompleteOnboarding(ctx, principal.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		current, err := queries.GetUser(ctx, principal.UserID)
		if errors.Is(err, pgx.ErrNoRows) {
			return Profile{}, errSession
		}
		if err != nil {
			return Profile{}, err
		}
		if current.Handle == nil {
			return Profile{}, apierr.BadRequest("HANDLE_REQUIRED", "Pick a handle before finishing.")
		}
		return s.profileOf(current)
	}
	if err != nil {
		return Profile{}, err
	}

	firstName, _, _ := strings.Cut(user.FullName, " ")
	if err := s.emails.EnqueueEmail(ctx, tx, mail.Welcome(user.Email, firstName)); err != nil {
		return Profile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Profile{}, err
	}
	return s.profileOf(user)
}

// ---- changing the sign-in email ----

func ownedSubject(email, userID string) string { return email + "/" + userID }

// RequestEmailChange sends a code to the new address and another to the
// address in use now; the change needs both. It doesn't say whether another
// account uses the new address: that is only revealed to someone who proves
// they can read its inbox, when they enter the code.
func (s *Service) RequestEmailChange(ctx context.Context, principal auth.Principal, newEmail string) (CodeReceipt, error) {
	user, err := s.queries.GetUser(ctx, principal.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return CodeReceipt{}, errSession
	}
	if err != nil {
		return CodeReceipt{}, err
	}
	changed, err := s.queries.SetPendingEmail(ctx, identitydb.SetPendingEmailParams{ID: principal.UserID, PendingEmail: &newEmail})
	if err != nil {
		return CodeReceipt{}, err
	}
	if changed == 0 {
		return CodeReceipt{}, apierr.BadRequest("EMAIL_UNCHANGED", "That's already your email.")
	}
	receipt, err := s.issueCode(ctx, newEmail, purposeEmailChange, ownedSubject(newEmail, principal.UserID), mail.EmailChangeCode)
	if err != nil {
		return CodeReceipt{}, err
	}
	toCurrent := func(to, code string, minutes int) mail.Message {
		return mail.EmailChangeCurrentCode(to, newEmail, code, minutes)
	}
	if _, err := s.issueCode(ctx, user.Email, purposeEmailChangeCurrent, ownedSubject(user.Email, principal.UserID), toCurrent); err != nil {
		return CodeReceipt{}, err
	}
	return receipt, nil
}

func (s *Service) CancelEmailChange(ctx context.Context, principal auth.Principal) error {
	return s.queries.ClearPendingEmail(ctx, principal.UserID)
}

// ConfirmEmailChange switches the sign-in email once the codes sent to the
// new address and to the current one both check out, tells the old address
// it happened, and signs out every other device.
func (s *Service) ConfirmEmailChange(ctx context.Context, principal auth.Principal, newEmail, code, currentCode string) (Profile, error) {
	current, err := s.queries.GetUser(ctx, principal.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, errSession
	}
	if err != nil {
		return Profile{}, err
	}
	currentHash, err := s.checkCode(ctx, current.Email, purposeEmailChangeCurrent, ownedSubject(current.Email, principal.UserID), currentCode)
	if err != nil {
		return Profile{}, currentCodeError(err)
	}
	storedHash, err := s.checkCode(ctx, newEmail, purposeEmailChange, ownedSubject(newEmail, principal.UserID), code)
	if err != nil {
		return Profile{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Profile{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	previous, err := queries.GetUser(ctx, principal.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, errSession
	}
	if err != nil {
		return Profile{}, err
	}
	used, err := queries.DeleteEmailCode(ctx, identitydb.DeleteEmailCodeParams{Email: newEmail, Purpose: purposeEmailChange, CodeHash: storedHash})
	if err != nil {
		return Profile{}, err
	}
	if used == 0 {
		return Profile{}, errCodeExpired
	}
	if used, err = queries.DeleteEmailCode(ctx, identitydb.DeleteEmailCodeParams{Email: previous.Email, Purpose: purposeEmailChangeCurrent, CodeHash: currentHash}); err != nil {
		return Profile{}, err
	}
	if used == 0 {
		return Profile{}, currentCodeError(errCodeExpired)
	}

	user, err := queries.ConfirmEmailChange(ctx, identitydb.ConfirmEmailChangeParams{ID: principal.UserID, PendingEmail: &newEmail})
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Cancelled, or replaced by a newer request, after this code went out.
		return Profile{}, errCodeExpired
	case errors.As(err, &pgErr) && pgErr.Code == "23505":
		return Profile{}, apierr.Conflict("EMAIL_TAKEN", "Another Vera account uses that email.")
	case err != nil:
		return Profile{}, err
	}

	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: principal.UserID, Action: "user.email_changed", SubjectType: "user", SubjectID: principal.UserID,
	}); err != nil {
		return Profile{}, err
	}
	if err := s.emails.EnqueueEmail(ctx, tx, mail.EmailChanged(previous.Email, newEmail)); err != nil {
		return Profile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Profile{}, err
	}
	// Whoever else was signed in signs in again, with the new address.
	if _, err := s.RevokeOtherSessions(ctx, principal); err != nil {
		return Profile{}, err
	}
	return s.profileOf(user)
}

// currentCodeError names the field for the current address's code, so the
// app can tell which of the two codes was wrong.
func currentCodeError(err error) error {
	if e, ok := apierr.From(err); ok && e.Status == 400 {
		return apierr.BadRequest(e.Code, e.Message+" (the code sent to your current email)").WithDetails(map[string]string{"field": "currentCode"})
	}
	return err
}

// ---- deleting the account ----

// Blocker is something that has to be settled before an account can go,
// such as tickets for an upcoming event or money still owed to the person.
type Blocker struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Count       int    `json:"count,omitempty"`
	AmountKobo  int64  `json:"amountKobo,omitempty"`
	UntilUnixMs int64  `json:"untilUnixMs,omitempty"`
}

// DeletionBlockers lists what one part of Vera needs settled first.
type DeletionBlockers func(ctx context.Context, userID string) ([]Blocker, error)

type DeletionCheck struct {
	CanDelete       bool      `json:"canDelete"`
	Blockers        []Blocker `json:"blockers"`
	Email           string    `json:"email"`
	EraseWithinDays int       `json:"eraseWithinDays"`
}

func (s *Service) deletionBlockers(ctx context.Context, userID string) ([]Blocker, error) {
	blockers := []Blocker{}
	for _, list := range s.blockers {
		found, err := list(ctx, userID)
		if err != nil {
			return nil, err
		}
		blockers = append(blockers, found...)
	}
	return blockers, nil
}

func (s *Service) DeletionCheck(ctx context.Context, principal auth.Principal) (DeletionCheck, error) {
	user, err := s.queries.GetUser(ctx, principal.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeletionCheck{}, errSession
	}
	if err != nil {
		return DeletionCheck{}, err
	}
	blockers, err := s.deletionBlockers(ctx, principal.UserID)
	if err != nil {
		return DeletionCheck{}, err
	}
	return DeletionCheck{CanDelete: len(blockers) == 0, Blockers: blockers, Email: user.Email, EraseWithinDays: eraseWithinDays}, nil
}

func blockedError(blockers []Blocker) error {
	return apierr.Conflict("DELETION_BLOCKED", "Settle the things listed first.").WithDetails(map[string]any{"blockers": blockers})
}

// RequestDeletionCode emails the code that confirms it's really the account holder.
func (s *Service) RequestDeletionCode(ctx context.Context, principal auth.Principal) (CodeReceipt, error) {
	check, err := s.DeletionCheck(ctx, principal)
	if err != nil {
		return CodeReceipt{}, err
	}
	if !check.CanDelete {
		return CodeReceipt{}, blockedError(check.Blockers)
	}
	return s.issueCode(ctx, check.Email, purposeAccountDelete, ownedSubject(check.Email, principal.UserID), mail.AccountDeletionCode)
}

// DeleteAccount deletes the account once the emailed code checks out.
//
// Straight away the profile is wiped, the email is freed, every device is
// signed out and loses its push token, and follows and blocks go. Tickets and
// payments are kept for the receipts the law requires, with nothing on them
// that names the person; later milestones erase the rest of what they made
// (messages, posts) within eraseWithinDays.
func (s *Service) DeleteAccount(ctx context.Context, principal auth.Principal, code string) (DeletionCheck, error) {
	user, err := s.queries.GetUser(ctx, principal.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeletionCheck{}, errSession
	}
	if err != nil {
		return DeletionCheck{}, err
	}
	storedHash, err := s.checkCode(ctx, user.Email, purposeAccountDelete, ownedSubject(user.Email, user.ID), code)
	if err != nil {
		return DeletionCheck{}, err
	}
	// Checked again: something may have changed since the code went out.
	blockers, err := s.deletionBlockers(ctx, user.ID)
	if err != nil {
		return DeletionCheck{}, err
	}
	if len(blockers) > 0 {
		return DeletionCheck{}, blockedError(blockers)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return DeletionCheck{}, err
	}
	defer tx.Rollback(ctx)

	result, err := s.queries.WithTx(tx).DeleteAccount(ctx, identitydb.DeleteAccountParams{
		ID: user.ID, Email: user.Email, CodeHash: storedHash,
	})
	if err != nil {
		return DeletionCheck{}, err
	}
	if !result.Deleted {
		// The code was used up by a request that got here first.
		return DeletionCheck{}, errCodeExpired
	}
	ended := result.EndedSessions
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: user.ID, Action: "user.deleted", SubjectType: "user", SubjectID: user.ID,
		Metadata: map[string]any{"sessionsEnded": len(ended)},
	}); err != nil {
		return DeletionCheck{}, err
	}
	if err := s.emails.EnqueueEmail(ctx, tx, mail.AccountDeletionStarted(user.Email, eraseWithinDays)); err != nil {
		return DeletionCheck{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return DeletionCheck{}, err
	}
	if err := s.revocations.Revoke(ctx, ended...); err != nil {
		return DeletionCheck{}, err
	}
	return DeletionCheck{CanDelete: true, Blockers: []Blocker{}, EraseWithinDays: eraseWithinDays}, nil
}

// ---- push tokens ----

// The worker opens push tokens with the same context, in package notify.
func pushContext(sessionID string) string { return notify.PushTokenContext(sessionID) }

// RegisterPushToken attaches the device's push token to the session making
// the request. Signing that session out drops the token with it.
func (s *Service) RegisterPushToken(ctx context.Context, principal auth.Principal, token string) error {
	sealed, err := s.cipher.Encrypt(token, pushContext(principal.SessionID))
	if err != nil {
		return err
	}
	hash := secure.HashToken(token)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	if err := queries.MovePushToken(ctx, identitydb.MovePushTokenParams{TokenHash: &hash, SessionID: principal.SessionID}); err != nil {
		return err
	}
	updated, err := queries.SetPushToken(ctx, identitydb.SetPushTokenParams{
		SessionID: principal.SessionID, UserID: principal.UserID, TokenEncrypted: &sealed, TokenHash: &hash,
	})
	if err != nil {
		return err
	}
	if updated == 0 {
		return errSession
	}
	return tx.Commit(ctx)
}

func (s *Service) RemovePushToken(ctx context.Context, principal auth.Principal) error {
	return s.queries.ClearPushToken(ctx, identitydb.ClearPushTokenParams{SessionID: principal.SessionID, UserID: principal.UserID})
}

// ---- codes for other parts of the app ----

// RequestPayoutCode emails the account holder a code that lets them change
// where their money is paid out.
func (s *Service) RequestPayoutCode(ctx context.Context, principal auth.Principal) (CodeReceipt, error) {
	user, err := s.queries.GetUser(ctx, principal.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return CodeReceipt{}, errSession
	}
	if err != nil {
		return CodeReceipt{}, err
	}
	return s.issueCode(ctx, user.Email, purposePayoutAccount, ownedSubject(user.Email, user.ID), mail.PayoutAccountCode)
}

// PayoutCode is a checked payout-account code. Use spends it inside the
// caller's transaction, so it is only used up if the change is saved.
type PayoutCode struct {
	Email string
	use   func(ctx context.Context, tx pgx.Tx) error
}

func (c PayoutCode) Use(ctx context.Context, tx pgx.Tx) error { return c.use(ctx, tx) }

// CheckPayoutCode checks a payout-account code (counting a wrong one
// against the limit) without spending it yet.
func (s *Service) CheckPayoutCode(ctx context.Context, principal auth.Principal, code string) (PayoutCode, error) {
	user, err := s.queries.GetUser(ctx, principal.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PayoutCode{}, errSession
	}
	if err != nil {
		return PayoutCode{}, err
	}
	storedHash, err := s.checkCode(ctx, user.Email, purposePayoutAccount, ownedSubject(user.Email, user.ID), code)
	if err != nil {
		return PayoutCode{}, err
	}
	return PayoutCode{Email: user.Email, use: func(ctx context.Context, tx pgx.Tx) error {
		used, err := s.queries.WithTx(tx).DeleteEmailCode(ctx, identitydb.DeleteEmailCodeParams{Email: user.Email, Purpose: purposePayoutAccount, CodeHash: storedHash})
		if err != nil {
			return err
		}
		if used == 0 {
			return errCodeExpired
		}
		return nil
	}}, nil
}
