// Package together is going to a date with friends: a group with its own
// chat, invites, tickets the owner sends, and friends paying the owner back
// through Paystack. The friend pays Paystack's fee on top; Vera takes
// nothing; the money is the owner's to withdraw straight away. If the date
// is called off, paid shares are refunded.
package together

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/together/togetherdb"
)

// ReferencePrefix marks a payback's Paystack reference, so the shared
// payment webhook knows to send it here.
const ReferencePrefix = "VRT-"

// GroupSize is how many people a group holds, its owner included.
const GroupSize = 12

var (
	errGroupNotFound = apierr.New(404, "GROUP_NOT_FOUND", "That group doesn't exist, or you're not in it.")
	errShareNotFound = apierr.New(404, "SHARE_NOT_FOUND", "That doesn't exist, or isn't yours.")
	errOwnerOnly     = apierr.New(403, "OWNER_ONLY", "Only the person who made the group can do that.")
	errNoPayments    = apierr.New(503, "PAYMENTS_UNAVAILABLE", "Payments aren't available right now.")
)

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

type Notifier interface {
	Send(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) (int, error)
}

// Tickets offers a ticket inside the caller's transaction.
type Tickets interface {
	SendWithin(ctx context.Context, tx pgx.Tx, sender auth.Principal, ticketID, toUserID, toHandle string) (string, error)
}

type Options struct {
	Pool       *pgxpool.Pool
	Paystack   *payments.Gateway
	Tickets    Tickets
	Notifier   Notifier
	ReturnURLs []string
	// SettleAfter is how long after a date ends its paybacks can be
	// withdrawn, as for sales.
	SettleAfter time.Duration
}

type Service struct {
	pool       *pgxpool.Pool
	queries    *togetherdb.Queries
	paystack   *payments.Gateway
	tickets    Tickets
	notifier   Notifier
	returnURLs []string
	settle     time.Duration
	now        func() time.Time
}

func NewService(o Options) *Service {
	return &Service{
		pool: o.Pool, queries: togetherdb.New(o.Pool), paystack: o.Paystack, tickets: o.Tickets,
		notifier: o.Notifier, returnURLs: o.ReturnURLs, settle: o.SettleAfter, now: time.Now,
	}
}

// PaybackFee is Paystack's charge on a payback, worked out so that once
// Paystack takes its fee from what the friend pays, the full price is left.
func PaybackFee(amountKobo int64) int64 {
	if amountKobo <= 0 {
		return 0
	}
	total := amountKobo
	// The fee depends on the total it's charged on; a few rounds settle it.
	for range 5 {
		next := amountKobo + paystack.EstimateFee(total)
		if next == total {
			break
		}
		total = next
	}
	return total - amountKobo
}

// ---- shapes ----

type Member struct {
	UserID    string  `json:"userId"`
	FullName  string  `json:"fullName"`
	Handle    *string `json:"handle"`
	AvatarURL string  `json:"avatarUrl"`
	Status    string  `json:"status"`
}

type Share struct {
	ID             string     `json:"id"`
	TicketID       string     `json:"ticketId"`
	MemberID       string     `json:"memberId"`
	AmountKobo     int64      `json:"amountKobo"`
	FeeKobo        int64      `json:"feeKobo"`
	TotalKobo      int64      `json:"totalKobo"`
	Status         string     `json:"status"`
	TicketAccepted bool       `json:"ticketAccepted"`
	OfferStatus    string     `json:"offerStatus"`
	CreatedAt      time.Time  `json:"createdAt"`
	PaidAt         *time.Time `json:"paidAt"`
}

type Group struct {
	ID             string    `json:"id"`
	EventID        string    `json:"eventId"`
	DateID         string    `json:"dateId"`
	EventName      string    `json:"eventName"`
	EventImageURL  string    `json:"eventImageUrl"`
	StartsAt       time.Time `json:"startsAt"`
	EndsAt         time.Time `json:"endsAt"`
	OwnerID        string    `json:"ownerId"`
	ConversationID string    `json:"conversationId"`
	// Open: the date is on and still to come, so invites and tickets can go.
	Open     bool     `json:"open"`
	IsOwner  bool     `json:"isOwner"`
	MyStatus string   `json:"myStatus"`
	Members  []Member `json:"members"`
	// The owner sees every share; a friend only their own.
	Shares []Share `json:"shares"`
}

// ---- groups ----

// Create makes (or finds) the person's group for a date.
func (s *Service) Create(ctx context.Context, owner auth.Principal, dateID string) (Group, error) {
	row, err := s.queries.CreateGroup(ctx, togetherdb.CreateGroupParams{OwnerID: owner.UserID, DateID: dateID})
	if err != nil {
		return Group{}, err
	}
	if !row.DateOk && row.GroupID == "" {
		return Group{}, apierr.Conflict("DATE_NOT_OPEN", "That date isn't on, or is over.")
	}
	groupID := row.GroupID
	if groupID == "" {
		// Another request made it at the same moment: it's there now.
		if groupID, err = s.queries.FindGroup(ctx, togetherdb.FindGroupParams{OwnerID: owner.UserID, DateID: dateID}); err != nil {
			return Group{}, err
		}
	}
	return s.Group(ctx, owner, groupID)
}

// Group is a group as one of its people (or someone invited) sees it.
func (s *Service) Group(ctx context.Context, viewer auth.Principal, groupID string) (Group, error) {
	row, err := s.queries.GroupView(ctx, togetherdb.GroupViewParams{ViewerID: viewer.UserID, GroupID: groupID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Group{}, errGroupNotFound
	}
	if err != nil {
		return Group{}, err
	}
	group := Group{
		ID: row.ID, EventID: row.EventID, DateID: row.DateID, EventName: row.EventName, EventImageURL: row.EventImageUrl,
		StartsAt: row.StartsAt, EndsAt: row.EndsAt, OwnerID: row.OwnerID, ConversationID: row.ConversationID,
		Open: row.Open, IsOwner: row.OwnerID == viewer.UserID, MyStatus: row.MyStatus,
	}
	if err := json.Unmarshal(row.Members, &group.Members); err != nil {
		return Group{}, fmt.Errorf("together: reading members: %w", err)
	}
	if err := json.Unmarshal(row.Shares, &group.Shares); err != nil {
		return Group{}, fmt.Errorf("together: reading shares: %w", err)
	}
	return group, nil
}

type GroupSummary struct {
	ID          string    `json:"id"`
	EventID     string    `json:"eventId"`
	DateID      string    `json:"dateId"`
	EventName   string    `json:"eventName"`
	StartsAt    time.Time `json:"startsAt"`
	IsOwner     bool      `json:"isOwner"`
	MyStatus    string    `json:"myStatus"`
	JoinedCount int32     `json:"joinedCount"`
}

// Mine lists the groups someone is in or invited to.
func (s *Service) Mine(ctx context.Context, viewer auth.Principal, dateID string) ([]GroupSummary, error) {
	params := togetherdb.MyGroupsParams{ViewerID: viewer.UserID}
	if dateID != "" {
		params.DateID = &dateID
	}
	rows, err := s.queries.MyGroups(ctx, params)
	if err != nil {
		return nil, err
	}
	out := make([]GroupSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, GroupSummary{
			ID: row.ID, EventID: row.EventID, DateID: row.DateID, EventName: row.EventName, StartsAt: row.StartsAt,
			IsOwner: row.OwnerID == viewer.UserID, MyStatus: row.MyStatus, JoinedCount: row.JoinedCount,
		})
	}
	return out, nil
}

// Invite asks people in. People who can't be asked (blocked, gone, already
// in) are skipped without saying so; if those left don't fit, nobody is.
func (s *Service) Invite(ctx context.Context, owner auth.Principal, groupID string, userIDs []string) ([]string, error) {
	if len(userIDs) < 1 || len(userIDs) > GroupSize-1 {
		return nil, invalid("userIds", fmt.Sprintf("Invite 1 to %d people at a time.", GroupSize-1))
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).Invite(ctx, togetherdb.InviteParams{GroupID: groupID, OwnerID: owner.UserID, UserIds: userIDs})
	if err != nil {
		return nil, err
	}
	switch {
	case !row.IsOwner:
		// Not their group, not a group, or the date has passed: one answer.
		return nil, apierr.New(404, "GROUP_NOT_FOUND", "That group doesn't exist, isn't yours, or its date has passed.")
	case !row.Fits:
		return nil, apierr.Conflict("GROUP_FULL", fmt.Sprintf("A group holds %d people.", GroupSize))
	}
	notifications := make([]notify.Notification, 0, len(row.Invited))
	for _, userID := range row.Invited {
		notifications = append(notifications, notify.Notification{
			UserID: userID, ActorID: owner.UserID, Kind: notify.KindTogetherInvite,
			Title: row.EventName, Body: row.OwnerName + " wants you to come along.",
			Data: map[string]string{"groupId": groupID},
		})
	}
	if _, err := s.notifier.Send(ctx, tx, notifications...); err != nil {
		return nil, err
	}
	return row.Invited, tx.Commit(ctx)
}

// Respond is someone invited saying yes (joining the group's chat) or no.
func (s *Service) Respond(ctx context.Context, member auth.Principal, groupID string, accept bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).Respond(ctx, togetherdb.RespondParams{GroupID: groupID, UserID: member.UserID, Accept: accept})
	if err != nil {
		return err
	}
	if !row.Responded {
		return apierr.Conflict("NO_INVITE", "There's no invite waiting for you in that group.")
	}
	if accept {
		if _, err := s.notifier.Send(ctx, tx, notify.Notification{
			UserID: row.OwnerID, ActorID: member.UserID, EventID: row.EventID, Kind: notify.KindTogetherJoined,
			Title: row.EventName, Body: row.MemberName + " is coming with you.", Data: map[string]string{"groupId": groupID},
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Leave takes a friend out of a group and its chat. What they hold and
// owe stays as it is. The owner can't leave their own group.
func (s *Service) Leave(ctx context.Context, member auth.Principal, groupID string) error {
	left, err := s.queries.Leave(ctx, togetherdb.LeaveParams{GroupID: groupID, UserID: member.UserID})
	if err != nil {
		return err
	}
	if !left {
		return errGroupNotFound
	}
	return nil
}

// Remind nudges someone who hasn't answered an invite, once a day.
func (s *Service) Remind(ctx context.Context, owner auth.Principal, groupID, userID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).Remind(ctx, togetherdb.RemindParams{GroupID: groupID, UserID: userID, OwnerID: owner.UserID})
	if err != nil {
		return err
	}
	switch {
	case !row.Invited:
		return apierr.New(404, "INVITE_NOT_FOUND", "That person isn't waiting on an invite from you.")
	case !row.Reminded:
		return apierr.New(429, "REMIND_LIMIT", "You can remind them once a day.")
	}
	if _, err := s.notifier.Send(ctx, tx, notify.Notification{
		UserID: userID, ActorID: owner.UserID, Kind: notify.KindTogetherInvite,
		Title: row.EventName, Body: row.OwnerName + " is still hoping you'll come.", Data: map[string]string{"groupId": groupID},
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- tickets and shares ----

type SendInput struct {
	TicketID string
	UserID   string
	// OnMe: the owner is treating them; nothing to pay back.
	OnMe bool
}

// SendTicket offers one of the owner's tickets to a friend in the group,
// and records what the friend owes for it (the price the owner paid), or
// that it's on the owner. A free ticket is always on the owner.
func (s *Service) SendTicket(ctx context.Context, owner auth.Principal, groupID string, in SendInput) (Group, error) {
	if in.UserID == owner.UserID {
		return Group{}, invalid("userId", "Send it to someone in the group.")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Group{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	check, err := queries.ShareCheck(ctx, togetherdb.ShareCheckParams{GroupID: groupID, OwnerID: owner.UserID, MemberID: in.UserID, TicketID: in.TicketID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Group{}, errGroupNotFound
	}
	if err != nil {
		return Group{}, err
	}
	switch {
	case !check.IsOwner:
		return Group{}, errOwnerOnly
	case !check.MemberJoined:
		return Group{}, apierr.Conflict("NOT_A_MEMBER", "They need to join the group first.")
	case check.PriceKobo < 0:
		return Group{}, apierr.Conflict("TICKET_NOT_SENDABLE", "Send one of your own unused tickets for this group's date.")
	}
	transferID, err := s.tickets.SendWithin(ctx, tx, owner, in.TicketID, in.UserID, "")
	if err != nil {
		return Group{}, err
	}
	status, fee := "open", PaybackFee(check.PriceKobo)
	if in.OnMe || check.PriceKobo == 0 {
		status, fee = "on_me", 0
	}
	if _, err := queries.InsertShare(ctx, togetherdb.InsertShareParams{
		GroupID: groupID, TicketID: in.TicketID, TransferID: transferID, OwnerID: owner.UserID, MemberID: in.UserID,
		AmountKobo: check.PriceKobo, FeeKobo: fee, Status: status,
	}); err != nil {
		return Group{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Group{}, err
	}
	return s.Group(ctx, owner, groupID)
}

// OnMe lets a friend off paying for a ticket.
func (s *Service) OnMe(ctx context.Context, owner auth.Principal, shareID string) error {
	if _, err := s.queries.OnMe(ctx, togetherdb.OnMeParams{ShareID: shareID, OwnerID: owner.UserID}); errors.Is(err, pgx.ErrNoRows) {
		return apierr.Conflict("SHARE_NOT_OPEN", "Only an unpaid share of yours can be put on you.")
	} else if err != nil {
		return err
	}
	return nil
}

// Nudge reminds a friend who owes the owner, once a day.
func (s *Service) Nudge(ctx context.Context, owner auth.Principal, shareID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).Nudge(ctx, togetherdb.NudgeParams{ShareID: shareID, OwnerID: owner.UserID})
	if err != nil {
		return err
	}
	switch {
	case !row.Owes:
		return apierr.Conflict("SHARE_NOT_OPEN", "Only an unpaid share of yours can be nudged.")
	case !row.Nudged:
		return apierr.New(429, "NUDGE_LIMIT", "You can nudge them once a day.")
	}
	if _, err := s.notifier.Send(ctx, tx, notify.Notification{
		UserID: row.MemberID, ActorID: owner.UserID, EventID: row.EventID, Kind: notify.KindTogetherNudge,
		Title: row.EventName, Body: fmt.Sprintf("%s is waiting on %s for your ticket.", row.OwnerName, mail.Naira(row.TotalKobo)),
		Data: map[string]string{"shareId": shareID},
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- paying back ----

type Payment struct {
	ShareID          string `json:"shareId"`
	AmountKobo       int64  `json:"amountKobo"`
	FeeKobo          int64  `json:"feeKobo"`
	TotalKobo        int64  `json:"totalKobo"`
	Reference        string `json:"reference"`
	AuthorizationURL string `json:"authorizationUrl"`
	Status           string `json:"status"`
}

func (s *Service) returnURL(requested string) (string, error) {
	if len(s.returnURLs) == 0 {
		return "", errNoPayments
	}
	if requested == "" {
		return s.returnURLs[0], nil
	}
	if !slices.Contains(s.returnURLs, requested) {
		return "", invalid("returnUrl", "That return address isn't allowed.")
	}
	return requested, nil
}

func newReference() (string, error) {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(ReferencePrefix)
	for _, c := range raw {
		b.WriteByte(alphabet[int(c)%len(alphabet)])
	}
	return b.String(), nil
}

// Pay starts (or returns) the friend's payment for their share, once
// they've accepted the ticket. The amount is the server's: the price the
// owner paid plus Paystack's fee.
func (s *Service) Pay(ctx context.Context, member auth.Principal, shareID, requestedReturn string, payWith payments.Choice) (Payment, error) {
	share, err := s.queries.ShareToPay(ctx, togetherdb.ShareToPayParams{ShareID: shareID, MemberID: member.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, errShareNotFound
	}
	if err != nil {
		return Payment{}, err
	}
	payment := Payment{ShareID: share.ID, AmountKobo: share.AmountKobo, FeeKobo: share.FeeKobo, TotalKobo: share.AmountKobo + share.FeeKobo, Status: share.Status}
	switch {
	case share.Status == "paid":
		return Payment{}, apierr.Conflict("ALREADY_PAID", "You've already paid this back.")
	case share.Status != "open":
		return Payment{}, apierr.Conflict("SHARE_NOT_OPEN", "There's nothing to pay for this ticket.")
	case !share.DateOn:
		return Payment{}, apierr.Conflict("DATE_CANCELLED", "That date was called off, so there's nothing to pay.")
	case !share.TicketAccepted:
		return Payment{}, apierr.Conflict("TICKET_NOT_ACCEPTED", "Accept the ticket first, then pay for it.")
	}
	if share.PaymentReference != nil && share.AuthorizationUrl != nil {
		payment.Reference, payment.AuthorizationURL = *share.PaymentReference, *share.AuthorizationUrl
		return payment, nil
	}
	if !s.paystack.Configured() {
		return Payment{}, errNoPayments
	}
	callback, err := s.returnURL(requestedReturn)
	if err != nil {
		return Payment{}, err
	}
	reference, err := newReference()
	if err != nil {
		return Payment{}, err
	}
	if err := s.paystack.Check(ctx, member.UserID, payWith); err != nil {
		return Payment{}, err
	}
	// The share is claimed for this payment first: a saved card is charged
	// on the spot, and two taps mustn't both charge it.
	claimed, err := s.queries.SetSharePayment(ctx, togetherdb.SetSharePaymentParams{ShareID: share.ID, Reference: reference, AuthorizationUrl: ""})
	if err != nil {
		return Payment{}, err
	}
	if claimed == 0 {
		// Another request started one first; use that one.
		return s.Pay(ctx, member, shareID, requestedReturn, payments.Choice{})
	}
	started, err := s.paystack.Start(ctx, payments.Request{UserID: member.UserID, Choice: payWith, InitializeRequest: paystack.InitializeRequest{
		Email: share.MemberEmail, AmountKobo: payment.TotalKobo, Currency: share.Currency, Reference: reference,
		CallbackURL: callback, Metadata: map[string]any{"togetherShareId": share.ID, "eventId": share.EventID},
	}})
	if err != nil {
		if releaseErr := s.queries.ReleaseSharePayment(ctx, togetherdb.ReleaseSharePaymentParams{ShareID: share.ID, Reference: reference}); releaseErr != nil {
			slog.ErrorContext(ctx, "releasing a payback that didn't start", "share", share.ID, "error", releaseErr)
		}
		return Payment{}, err
	}
	payment.Reference = reference
	if started.Settled != nil {
		if err := s.Confirm(ctx, *started.Settled); err != nil {
			// The money has moved; the webhook or a check finishes it.
			slog.ErrorContext(ctx, "confirming a payback by saved card", "share", share.ID, "error", err)
			return payment, nil
		}
		payment.Status = "paid"
		return payment, nil
	}
	if started.AuthorizationURL != nil {
		payment.AuthorizationURL = *started.AuthorizationURL
		if err := s.queries.SetSharePaymentURL(ctx, togetherdb.SetSharePaymentURLParams{ShareID: share.ID, Reference: reference, AuthorizationUrl: payment.AuthorizationURL}); err != nil {
			return Payment{}, err
		}
	}
	return payment, nil
}

// Verify asks Paystack about a friend's payment and settles it.
func (s *Service) Verify(ctx context.Context, member auth.Principal, shareID string) (Group, error) {
	share, err := s.queries.ShareToPay(ctx, togetherdb.ShareToPayParams{ShareID: shareID, MemberID: member.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Group{}, errShareNotFound
	}
	if err != nil {
		return Group{}, err
	}
	if share.Status == "open" && share.PaymentReference != nil {
		txn, err := s.paystack.Verify(ctx, *share.PaymentReference)
		if err != nil {
			if paystack.NotFound(err) && share.PaymentStale {
				// A payment that never reached Paystack: let them start again.
				if err := s.queries.ReleaseSharePayment(ctx, togetherdb.ReleaseSharePaymentParams{ShareID: share.ID, Reference: *share.PaymentReference}); err != nil {
					return Group{}, err
				}
				return s.Group(ctx, member, share.GroupID)
			}
			slog.ErrorContext(ctx, "verifying a payback", "share", share.ID, "error", err)
			return Group{}, apierr.New(502, "PAYMENT_CHECK_FAILED", "We couldn't check the payment just now. Try again in a moment.")
		}
		if txn.Status == "failed" && (share.AuthorizationUrl == nil || *share.AuthorizationUrl == "") {
			// A saved card that was declined after Paystack went quiet.
			if err := s.queries.ReleaseSharePayment(ctx, togetherdb.ReleaseSharePaymentParams{ShareID: share.ID, Reference: *share.PaymentReference}); err != nil {
				return Group{}, err
			}
		}
		if err := s.Confirm(ctx, txn); err != nil {
			return Group{}, err
		}
	}
	return s.Group(ctx, member, share.GroupID)
}

// Confirm settles a payback from what Paystack reported (verify or the
// webhook). Locking the share makes the two arriving together safe. A
// payment that can't count (the share was waived or cancelled meanwhile,
// or the amount is wrong) is refunded by the worker.
func (s *Service) Confirm(ctx context.Context, txn paystack.Transaction) error {
	if txn.Status != "success" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	share, err := queries.LockShareByReference(ctx, txn.Reference)
	if errors.Is(err, pgx.ErrNoRows) {
		slog.WarnContext(ctx, "a payback for an unknown share", "reference", txn.Reference)
		return nil
	}
	if err != nil {
		return err
	}
	if share.Status == "paid" || share.Status == "refund_due" || share.Status == "refunded" {
		return nil // already settled
	}
	fee := txn.ProcessorFee()
	rightAmount := txn.AmountKobo == share.AmountKobo+share.FeeKobo && strings.EqualFold(txn.Currency, share.Currency)
	if share.Status == "open" && rightAmount {
		paidAt := txn.PaidAt
		if paidAt.IsZero() {
			paidAt = s.now()
		}
		if err := queries.MarkSharePaid(ctx, togetherdb.MarkSharePaidParams{ShareID: share.ID, PaidAt: paidAt, ProcessorFeeKobo: fee}); err != nil {
			return err
		}
		if _, err := s.notifier.Send(ctx, tx, notify.Notification{
			UserID: share.OwnerID, ActorID: share.MemberID, EventID: share.EventID, Kind: notify.KindTogetherPaid,
			Title: "Paid back", Body: fmt.Sprintf("%s paid you %s. It's in your wallet.", share.MemberName, mail.Naira(share.AmountKobo)),
			Data: map[string]string{"shareId": share.ID},
		}); err != nil {
			return err
		}
	} else {
		slog.WarnContext(ctx, "a payback can't be used and will be refunded", "share", share.ID, "status", share.Status, "amountKobo", txn.AmountKobo)
		if err := queries.MarkShareRefundDue(ctx, togetherdb.MarkShareRefundDueParams{ShareID: share.ID, ProcessorFeeKobo: fee}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// SendRefunds closes unpaid shares for dates called off and gives friends
// their money back for paid ones (and for payments that couldn't count).
// The worker runs it every few minutes.
// SettlePaybacks makes paybacks withdrawable once their date has been over
// for the settlement delay. The worker runs it.
func (s *Service) SettlePaybacks(ctx context.Context) (int, error) {
	n, err := s.queries.SettlePaybacks(ctx, s.settle)
	return int(n), err
}

func (s *Service) SendRefunds(ctx context.Context) (int, error) {
	if _, err := s.queries.CancelOpenShares(ctx); err != nil {
		return 0, err
	}
	due, err := s.queries.ShareRefundsDue(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, r := range due {
		refund := paystack.RefundRequest{Transaction: r.PaymentReference, AmountKobo: r.TotalKobo, Currency: r.Currency}
		if r.Status == "refund_due" {
			// A payment that never counted may not have been for the right
			// amount: with no amount, Paystack returns all of it.
			refund.AmountKobo, refund.Currency = 0, ""
		}
		if err := s.paystack.Refund(ctx, refund); err != nil {
			slog.ErrorContext(ctx, "payback refund not accepted by Paystack", "share", r.ID, "error", err)
			continue
		}
		if err := s.queries.MarkShareRefunded(ctx, togetherdb.MarkShareRefundedParams{ShareID: r.ID, WasPaid: r.Status == "paid"}); err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}
