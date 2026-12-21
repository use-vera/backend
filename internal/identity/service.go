// Package identity is sign-in, sessions and the user's own profile.
package identity

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/identity/identitydb"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/secure"
)

// The sign-in code rules, unchanged from the first backend.
const (
	codeLength     = 6
	codeTTL        = 10 * time.Minute
	resendCooldown = 30 * time.Second
	sendWindow     = time.Hour
	maxSends       = 5
	maxAttempts    = 5
	// Sign-in codes are limited per inbox and network (5 an hour, in the
	// handler) and per inbox only by a daily ceiling. A stranger can't use
	// up someone's codes from one network; locking them out takes many
	// networks, and even then only up to this ceiling. It also bounds
	// guessing: 30 codes with 5 tries each, a day.
	signInWindow   = 24 * time.Hour
	signInMaxSends = 30

	purposeSignIn      = "sign_in"
	purposeEmailChange = "email_change"
	// The second code for an email change, sent to the address in use now.
	purposeEmailChangeCurrent = "email_change_current"
	purposeAccountDelete      = "account_delete"
	purposePayoutAccount      = "payout_account"

	// Two refreshes can race on a flaky connection. For this long after a
	// rotation, the replaced token is treated as that race, not as theft.
	refreshGrace = 10 * time.Second
)

// EmailQueue queues an email inside the caller's transaction.
type EmailQueue interface {
	EnqueueEmail(ctx context.Context, tx pgx.Tx, message mail.Message) error
}

type Service struct {
	pool        *pgxpool.Pool
	queries     *identitydb.Queries
	tokens      *auth.Tokens
	cipher      *secure.FieldCipher
	codeKey     []byte
	emails      EmailQueue
	revocations *Revocations
	refreshTTL  time.Duration
	blockers    []DeletionBlockers
}

type Options struct {
	Pool        *pgxpool.Pool
	Tokens      *auth.Tokens
	Cipher      *secure.FieldCipher
	FieldKey    []byte
	Emails      EmailQueue
	Revocations *Revocations
	RefreshTTL  time.Duration
	// DeletionBlockers are asked, before an account is deleted, what still
	// has to be settled. Tickets and money register theirs as they land.
	DeletionBlockers []DeletionBlockers
}

func NewService(options Options) (*Service, error) {
	codeKey, err := secure.DeriveKey(options.FieldKey, "vera/identity/email-code")
	if err != nil {
		return nil, err
	}
	return &Service{
		pool:        options.Pool,
		queries:     identitydb.New(options.Pool),
		tokens:      options.Tokens,
		cipher:      options.Cipher,
		codeKey:     codeKey,
		emails:      options.Emails,
		revocations: options.Revocations,
		refreshTTL:  options.RefreshTTL,
		blockers:    options.DeletionBlockers,
	}, nil
}

// Device is what the client says about itself. It is shown back to the
// person in their session list and trusted for nothing else.
type Device struct {
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	AppVersion string `json:"appVersion"`
	UserAgent  string `json:"-"`
}

type SessionTokens struct {
	SessionID            string    `json:"sessionId"`
	AccessToken          string    `json:"accessToken"`
	AccessTokenExpiresAt time.Time `json:"accessTokenExpiresAt"`
	RefreshToken         string    `json:"refreshToken"`
}

// Profile is the signed-in person's own account, with everything the
// Profile and Settings screens need, so neither has to call twice.
type Profile struct {
	ID                  string      `json:"id"`
	Email               string      `json:"email"`
	PendingEmail        *string     `json:"pendingEmail"`
	FullName            string      `json:"fullName"`
	Handle              *string     `json:"handle"`
	AvatarURL           string      `json:"avatarUrl"`
	Bio                 string      `json:"bio"`
	Title               string      `json:"title"`
	City                string      `json:"city"`
	PhoneNumber         string      `json:"phoneNumber"`
	FollowersCount      int32       `json:"followersCount"`
	FollowingCount      int32       `json:"followingCount"`
	OnboardingCompleted bool        `json:"onboardingCompleted"`
	Preferences         Preferences `json:"preferences"`
	CreatedAt           time.Time   `json:"createdAt"`
}

type Preferences struct {
	Theme               string          `json:"theme"`
	WeeklyDigest        bool            `json:"weeklyDigest"`
	ShareActivity       bool            `json:"shareActivity"`
	MarketingOptIn      bool            `json:"marketingOptIn"`
	PreferredCategories []string        `json:"preferredCategories"`
	Push                PushPreferences `json:"push"`
}

// PushPreferences has one switch per push topic.
type PushPreferences struct {
	Reminders bool `json:"reminders"`
	Resale    bool `json:"resale"`
	EventChat bool `json:"eventChat"`
	Social    bool `json:"social"`
	Watches   bool `json:"watches"`
	Hosts     bool `json:"hosts"`
}

func phoneContext(userID string) string { return "users.phone:" + userID }

// profileOf presents a user row to its owner. The phone is unsealed here and
// nowhere else: only the account holder ever sees it.
func (s *Service) profileOf(user identitydb.User) (Profile, error) {
	phone := ""
	if user.PhoneEncrypted != nil {
		opened, err := s.cipher.Decrypt(*user.PhoneEncrypted, phoneContext(user.ID))
		if err != nil {
			return Profile{}, fmt.Errorf("identity: opening phone: %w", err)
		}
		phone = opened
	}
	categories := user.PreferredCategories
	if categories == nil {
		categories = []string{}
	}
	return Profile{
		ID: user.ID, Email: user.Email, PendingEmail: user.PendingEmail, FullName: user.FullName, Handle: user.Handle,
		AvatarURL: user.AvatarUrl, Bio: user.Bio, Title: user.Title, City: user.City, PhoneNumber: phone,
		FollowersCount: user.FollowersCount, FollowingCount: user.FollowingCount,
		OnboardingCompleted: user.OnboardingCompletedAt != nil, CreatedAt: user.CreatedAt,
		Preferences: Preferences{
			Theme: user.Theme, WeeklyDigest: user.WeeklyDigest, ShareActivity: user.ShareActivity,
			MarketingOptIn: user.MarketingOptIn, PreferredCategories: categories,
			Push: PushPreferences{
				Reminders: user.PushReminders, Resale: user.PushResale, EventChat: user.PushEventChat,
				Social: user.PushSocial, Watches: user.PushWatches, Hosts: user.PushHosts,
			},
		},
	}, nil
}

// codeHash binds a code to what it is for and who it is for. subject is the
// email for sign-in, and email plus account for changes made while signed
// in, so a code sent for one account can never act on another.
func (s *Service) codeHash(purpose, subject, code string) string {
	return secure.KeyedHash(s.codeKey, purpose, subject, code)
}

type CodeReceipt struct {
	Email            string `json:"email"`
	ExpiresInSeconds int    `json:"expiresInSeconds"`
	ResendInSeconds  int    `json:"resendInSeconds"`
}

// RequestCode emails a fresh sign-in code. It answers the same whether or
// not an account exists, so it can't be used to find out who is on Vera.
func (s *Service) RequestCode(ctx context.Context, email string) (CodeReceipt, error) {
	return s.issueCode(ctx, email, purposeSignIn, email, mail.SignInCode)
}

// issueCode stores a fresh code for one inbox and purpose and queues the
// email that carries it.
func (s *Service) issueCode(ctx context.Context, email, purpose, subject string, compose func(to, code string, minutes int) mail.Message) (CodeReceipt, error) {
	code, err := secure.RandomDigits(codeLength)
	if err != nil {
		return CodeReceipt{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return CodeReceipt{}, err
	}
	defer tx.Rollback(ctx)

	window, sends := limitsFor(purpose)
	_, err = s.queries.WithTx(tx).SaveEmailCode(ctx, identitydb.SaveEmailCodeParams{
		Email: email, Purpose: purpose, CodeHash: s.codeHash(purpose, subject, code),
		ExpiresAt: time.Now().Add(codeTTL), SendWindow: window, Cooldown: resendCooldown, MaxSends: int32(sends), // #nosec G115 -- small constants
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return CodeReceipt{}, s.explainCodeRefusal(ctx, email, purpose)
	}
	if err != nil {
		return CodeReceipt{}, err
	}

	// Queued in the same transaction: the code is only stored if its email
	// will be sent, so an inbox is never held in a cooldown for nothing.
	if err := s.emails.EnqueueEmail(ctx, tx, compose(email, code, int(codeTTL.Minutes()))); err != nil {
		return CodeReceipt{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CodeReceipt{}, err
	}

	return CodeReceipt{
		Email:            email,
		ExpiresInSeconds: int(codeTTL.Seconds()),
		ResendInSeconds:  int(resendCooldown.Seconds()),
	}, nil
}

// limitsFor is how many codes one inbox may be sent for a purpose, and over
// how long. Codes for a signed-in person are also limited per account.
func limitsFor(purpose string) (time.Duration, int) {
	if purpose == purposeSignIn {
		return signInWindow, signInMaxSends
	}
	return sendWindow, maxSends
}

func (s *Service) explainCodeRefusal(ctx context.Context, email, purpose string) error {
	existing, err := s.queries.GetEmailCode(ctx, identitydb.GetEmailCodeParams{Email: email, Purpose: purpose})
	if err != nil {
		return err
	}
	if wait := time.Until(existing.LastSentAt.Add(resendCooldown)); wait > 0 {
		return &apierr.Error{
			Status: 429, Code: "OTP_COOLDOWN",
			Message:           "Give it a few seconds before asking for another code.",
			RetryAfterSeconds: int(wait.Seconds()) + 1,
		}
	}
	window, _ := limitsFor(purpose)
	return &apierr.Error{
		Status: 429, Code: "OTP_SEND_LIMIT",
		Message:           "Too many codes asked for this email. Try again later.",
		RetryAfterSeconds: int(time.Until(existing.WindowStartedAt.Add(window)).Seconds()) + 1,
	}
}

var (
	errCodeExpired = apierr.BadRequest("OTP_EXPIRED", "That code has expired. Ask for a new one.")
	errCodeInvalid = apierr.BadRequest("OTP_INVALID", "That code isn't right.")
	errCodeLocked  = apierr.New(429, "OTP_LOCKED", "Too many wrong codes. Ask for a new one.")
	errDeleted     = apierr.Conflict("ACCOUNT_DELETED", "This account is being deleted. Contact support to restore it.")
	errSession     = apierr.Unauthorized("Your session has ended. Sign in again.")
)

type VerifyResult struct {
	// Status is "signed_in", or "needs_profile" when the email has no account yet.
	Status      string         `json:"status"`
	Session     *SessionTokens `json:"session,omitempty"`
	User        *Profile       `json:"user,omitempty"`
	SignupToken string         `json:"signupToken,omitempty"`
}

// VerifyCode checks an emailed code. An existing account is signed in; a new
// address gets a short-lived sign-up token and no account until a name is given.
func (s *Service) VerifyCode(ctx context.Context, email, code string, device Device) (VerifyResult, error) {
	storedHash, err := s.checkCode(ctx, email, purposeSignIn, email, code)
	if err != nil {
		return VerifyResult{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return VerifyResult{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	used, err := queries.DeleteEmailCode(ctx, identitydb.DeleteEmailCodeParams{Email: email, Purpose: purposeSignIn, CodeHash: storedHash})
	if err != nil {
		return VerifyResult{}, err
	}
	if used == 0 {
		return VerifyResult{}, errCodeExpired
	}

	user, err := queries.FindUserByEmail(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.Commit(ctx); err != nil {
			return VerifyResult{}, err
		}
		signupToken, err := s.tokens.IssueSignup(email)
		if err != nil {
			return VerifyResult{}, err
		}
		return VerifyResult{Status: "needs_profile", SignupToken: signupToken}, nil
	}
	if err != nil {
		return VerifyResult{}, err
	}
	if user.DeletedAt != nil {
		return VerifyResult{}, errDeleted
	}

	session, err := s.startSession(ctx, tx, user.ID, device, "session.created")
	if err != nil {
		return VerifyResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return VerifyResult{}, err
	}

	profile, err := s.profileOf(user)
	if err != nil {
		return VerifyResult{}, err
	}
	return VerifyResult{Status: "signed_in", Session: &session, User: &profile}, nil
}

// checkCode counts an attempt and compares the code. It returns the stored
// hash, which the caller deletes inside its own transaction to use the code up.
func (s *Service) checkCode(ctx context.Context, email, purpose, subject, code string) (string, error) {
	storedHash, err := s.queries.CountCodeAttempt(ctx, identitydb.CountCodeAttemptParams{
		Email: email, Purpose: purpose, MaxAttempts: maxAttempts,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		existing, lookupErr := s.queries.GetEmailCode(ctx, identitydb.GetEmailCodeParams{Email: email, Purpose: purpose})
		if lookupErr == nil && existing.ExpiresAt.After(time.Now()) && existing.Attempts >= maxAttempts {
			return "", errCodeLocked
		}
		if lookupErr != nil && !errors.Is(lookupErr, pgx.ErrNoRows) {
			return "", lookupErr
		}
		return "", errCodeExpired
	}
	if err != nil {
		return "", err
	}
	if !secure.EqualHash(storedHash, s.codeHash(purpose, subject, code)) {
		return "", errCodeInvalid
	}
	return storedHash, nil
}

type SignupInput struct {
	SignupToken    string
	FullName       string
	PhoneNumber    string
	MarketingOptIn bool
	Device         Device
}

type SignupResult struct {
	Session SessionTokens `json:"session"`
	User    Profile       `json:"user"`
}

// CompleteSignup creates the account for a verified email and signs it in.
func (s *Service) CompleteSignup(ctx context.Context, input SignupInput) (SignupResult, error) {
	email, err := s.tokens.VerifySignup(input.SignupToken)
	if err != nil {
		return SignupResult{}, apierr.New(401, "SIGNUP_TOKEN_INVALID", "This sign-up has expired. Start again with your email.")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return SignupResult{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	action := "user.created"
	user, err := queries.CreateUser(ctx, identitydb.CreateUserParams{
		Email: email, FullName: input.FullName, MarketingOptIn: input.MarketingOptIn,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// A double-tapped "Join": the account exists, so this one signs in.
		action = "session.created"
		if user, err = queries.FindUserByEmail(ctx, email); err != nil {
			return SignupResult{}, err
		}
		if user.DeletedAt != nil {
			return SignupResult{}, errDeleted
		}
	} else if err != nil {
		return SignupResult{}, err
	} else if input.PhoneNumber != "" {
		sealed, err := s.cipher.Encrypt(input.PhoneNumber, phoneContext(user.ID))
		if err != nil {
			return SignupResult{}, err
		}
		if err := queries.SetUserPhone(ctx, identitydb.SetUserPhoneParams{ID: user.ID, PhoneEncrypted: &sealed}); err != nil {
			return SignupResult{}, err
		}
		user.PhoneEncrypted = &sealed
	}

	session, err := s.startSession(ctx, tx, user.ID, input.Device, action)
	if err != nil {
		return SignupResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return SignupResult{}, err
	}
	profile, err := s.profileOf(user)
	if err != nil {
		return SignupResult{}, err
	}
	return SignupResult{Session: session, User: profile}, nil
}

func clientAddr(ctx context.Context) *netip.Addr {
	if addr, err := netip.ParseAddr(httpx.ClientIP(ctx)); err == nil {
		return &addr
	}
	return nil
}

func (s *Service) startSession(ctx context.Context, tx pgx.Tx, userID string, device Device, action string) (SessionTokens, error) {
	refreshToken, err := secure.RandomToken(32)
	if err != nil {
		return SessionTokens{}, err
	}

	sessionID, err := s.queries.WithTx(tx).StartSession(ctx, identitydb.StartSessionParams{
		UserID: userID, RefreshHash: secure.HashToken(refreshToken),
		DeviceName: device.Name, Platform: device.Platform, AppVersion: device.AppVersion, UserAgent: device.UserAgent,
		Ip: clientAddr(ctx), ExpiresAt: time.Now().Add(s.refreshTTL),
	})
	if err != nil {
		return SessionTokens{}, err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: userID, Action: action, SubjectType: "session", SubjectID: sessionID,
		Metadata: map[string]any{"platform": device.Platform},
	}); err != nil {
		return SessionTokens{}, err
	}

	accessToken, expiresAt, err := s.tokens.Issue(userID, sessionID)
	if err != nil {
		return SessionTokens{}, err
	}
	return SessionTokens{SessionID: sessionID, AccessToken: accessToken, AccessTokenExpiresAt: expiresAt, RefreshToken: refreshToken}, nil
}

// Refresh trades a refresh token for a new access token and a new refresh
// token. Each refresh token works once. If a replaced token turns up again
// later, someone else has a copy, and the session is ended for everyone.
func (s *Service) Refresh(ctx context.Context, refreshToken string) (SessionTokens, error) {
	presented := secure.HashToken(refreshToken)

	session, err := s.queries.GetSessionForRefresh(ctx, presented)
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionTokens{}, s.handleUnknownRefreshToken(ctx, presented)
	}
	if err != nil {
		return SessionTokens{}, err
	}
	if session.RevokedAt != nil || !session.ExpiresAt.After(time.Now()) {
		return SessionTokens{}, errSession
	}

	next, err := secure.RandomToken(32)
	if err != nil {
		return SessionTokens{}, err
	}
	rotated, err := s.queries.RotateSession(ctx, identitydb.RotateSessionParams{
		ID: session.ID, OldHash: presented, NewHash: secure.HashToken(next),
		Ip: clientAddr(ctx), ExpiresAt: time.Now().Add(s.refreshTTL),
	})
	if err != nil {
		return SessionTokens{}, err
	}
	if rotated == 0 {
		// Another refresh with the same token got there first.
		return SessionTokens{}, errSession
	}

	accessToken, expiresAt, err := s.tokens.Issue(session.UserID, session.ID)
	if err != nil {
		return SessionTokens{}, err
	}
	return SessionTokens{SessionID: session.ID, AccessToken: accessToken, AccessTokenExpiresAt: expiresAt, RefreshToken: next}, nil
}

func (s *Service) handleUnknownRefreshToken(ctx context.Context, presented string) error {
	replaced, err := s.queries.GetSessionByPreviousToken(ctx, &presented)
	if errors.Is(err, pgx.ErrNoRows) {
		return errSession
	}
	if err != nil {
		return err
	}
	withinGrace := replaced.RotatedAt != nil && time.Since(*replaced.RotatedAt) < refreshGrace
	if replaced.RevokedAt != nil || withinGrace {
		return errSession
	}

	// A token that was replaced a while ago is being used: it was copied.
	if err := s.endSessions(ctx, replaced.UserID, "refresh_token_reuse", replaced.ID); err != nil {
		return err
	}
	return errSession
}

// endSessions revokes specific sessions in Postgres and in Redis, and audits it.
func (s *Service) endSessions(ctx context.Context, userID, reason string, sessionIDs ...string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	ended := sessionIDs[:0:0]
	for _, id := range sessionIDs {
		rows, err := s.queries.WithTx(tx).RevokeSession(ctx, identitydb.RevokeSessionParams{ID: id, UserID: userID, Reason: &reason})
		if err != nil {
			return err
		}
		if rows == 0 {
			continue
		}
		ended = append(ended, id)
		if err := audit.Record(ctx, tx, audit.Event{
			ActorID: userID, Action: "session.revoked", SubjectType: "session", SubjectID: id,
			Metadata: map[string]any{"reason": reason},
		}); err != nil {
			return err
		}
	}
	if len(ended) == 0 {
		return apierr.NotFound("That session doesn't exist.")
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return s.revocations.Revoke(ctx, ended...)
}

// SignOut ends the session a refresh token belongs to. Signing out twice,
// or with a token that no longer exists, is not an error.
func (s *Service) SignOut(ctx context.Context, refreshToken string) error {
	ended, err := s.queries.RevokeSessionByRefreshHash(ctx, secure.HashToken(refreshToken))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := audit.Record(ctx, s.pool, audit.Event{
		ActorID: ended.UserID, Action: "session.revoked", SubjectType: "session", SubjectID: ended.ID,
		Metadata: map[string]any{"reason": "signed_out"},
	}); err != nil {
		return err
	}
	return s.revocations.Revoke(ctx, ended.ID)
}

type SessionSummary struct {
	ID         string    `json:"id"`
	DeviceName string    `json:"deviceName"`
	Platform   string    `json:"platform"`
	AppVersion string    `json:"appVersion"`
	CreatedAt  time.Time `json:"createdAt"`
	LastUsedAt time.Time `json:"lastUsedAt"`
	Current    bool      `json:"current"`
}

func (s *Service) ListSessions(ctx context.Context, principal auth.Principal) ([]SessionSummary, error) {
	rows, err := s.queries.ListSessions(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	sessions := make([]SessionSummary, 0, len(rows))
	for _, row := range rows {
		sessions = append(sessions, SessionSummary{
			ID: row.ID, DeviceName: row.DeviceName, Platform: row.Platform, AppVersion: row.AppVersion,
			CreatedAt: row.CreatedAt, LastUsedAt: row.LastUsedAt, Current: row.ID == principal.SessionID,
		})
	}
	return sessions, nil
}

// RevokeSession ends one of the caller's own sessions. Another person's
// session id is indistinguishable from one that doesn't exist.
func (s *Service) RevokeSession(ctx context.Context, principal auth.Principal, sessionID string) error {
	return s.endSessions(ctx, principal.UserID, "revoked_by_user", sessionID)
}

// RevokeOtherSessions ends every session except the one making the request.
func (s *Service) RevokeOtherSessions(ctx context.Context, principal auth.Principal) (int, error) {
	reason := "revoked_others"
	ended, err := s.queries.RevokeOtherSessions(ctx, identitydb.RevokeOtherSessionsParams{
		UserID: principal.UserID, KeepID: principal.SessionID, Reason: &reason,
	})
	if err != nil {
		return 0, err
	}
	if len(ended) == 0 {
		return 0, nil
	}
	if err := audit.Record(ctx, s.pool, audit.Event{
		ActorID: principal.UserID, Action: "session.revoked_others", SubjectType: "user", SubjectID: principal.UserID,
		Metadata: map[string]any{"count": len(ended)},
	}); err != nil {
		return 0, err
	}
	return len(ended), s.revocations.Revoke(ctx, ended...)
}

func (s *Service) Me(ctx context.Context, principal auth.Principal) (Profile, error) {
	user, err := s.queries.GetUser(ctx, principal.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, errSession
	}
	if err != nil {
		return Profile{}, err
	}
	return s.profileOf(user)
}

// ProfilePatch holds only the fields the caller sent; nil leaves a field as it is.
type ProfilePatch struct {
	FullName  *string
	Handle    *string
	AvatarURL *string
	Bio       *string
	Title     *string
	City      *string
	// Phone is nil to leave it alone; a pointer to "" clears it.
	Phone *string
}

func (s *Service) UpdateProfile(ctx context.Context, principal auth.Principal, patch ProfilePatch) (Profile, error) {
	var sealedPhone *string
	if patch.Phone != nil && *patch.Phone != "" {
		sealed, err := s.cipher.Encrypt(*patch.Phone, phoneContext(principal.UserID))
		if err != nil {
			return Profile{}, err
		}
		sealedPhone = &sealed
	}
	user, err := s.queries.UpdateProfile(ctx, identitydb.UpdateProfileParams{
		ID: principal.UserID, FullName: patch.FullName, Handle: patch.Handle,
		AvatarUrl: patch.AvatarURL, Bio: patch.Bio, Title: patch.Title, City: patch.City,
		SetPhone: patch.Phone != nil, PhoneEncrypted: sealedPhone,
	})
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Profile{}, errSession
	case errors.As(err, &pgErr) && pgErr.Code == "23505":
		// The unique index is the real guard; the availability check is a courtesy.
		return Profile{}, apierr.Conflict("HANDLE_TAKEN", "That handle is taken.")
	case err != nil:
		return Profile{}, fmt.Errorf("identity: updating profile: %w", err)
	}
	return s.profileOf(user)
}

type HandleAvailability struct {
	Handle    string `json:"handle"`
	Available bool   `json:"available"`
	// Reason says why not, in words that can be shown under the field.
	Reason string `json:"reason,omitempty"`
}

func (s *Service) HandleAvailability(ctx context.Context, raw string) (HandleAvailability, error) {
	handle := NormalizeHandle(raw)
	if err := ValidateHandle(handle); err != nil {
		return HandleAvailability{Handle: handle, Reason: err.Error()}, nil
	}
	taken, err := s.queries.HandleTaken(ctx, &handle)
	if err != nil {
		return HandleAvailability{}, err
	}
	if taken {
		return HandleAvailability{Handle: handle, Reason: "That handle is taken."}, nil
	}
	return HandleAvailability{Handle: handle, Available: true}, nil
}
