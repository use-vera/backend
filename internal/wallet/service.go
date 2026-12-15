// Package wallet is the money people hold on Vera: what organizers earn
// from sales, when it becomes theirs to take, the bank account it goes to,
// and withdrawals. Every movement is a row in a double-entry ledger, so
// balances are always sums and nothing appears or disappears.
package wallet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/identity"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/wallet/walletdb"
)

const (
	// MinWithdrawalKobo and MaxWithdrawalKobo bound one withdrawal (₦1,000
	// to ₦10,000,000, Paystack's most for one transfer).
	MinWithdrawalKobo int64 = 100_000
	MaxWithdrawalKobo int64 = 1_000_000_000
	// Paystack gives up on a transfer it keeps refusing after this many tries.
	maxSendAttempts = 8
	banksFor        = 24 * time.Hour
)

var (
	accountNumberPattern = regexp.MustCompile(`^[0-9]{10}$`)

	errNoPayoutAccount = apierr.Conflict("NO_PAYOUT_ACCOUNT", "Add the bank account to pay into first.")
	errNotEnough       = apierr.Conflict("NOT_ENOUGH_MONEY", "That's more than you can withdraw right now.")
	errUnknownBank     = apierr.BadRequest("VALIDATION_FAILED", "Pick a bank from the list.").WithDetails(map[string]string{"field": "bankCode"})
	errAccountNumber   = apierr.BadRequest("VALIDATION_FAILED", "A Nigerian account number is 10 digits.").WithDetails(map[string]string{"field": "accountNumber"})
	errAccountNotFound = apierr.BadRequest("ACCOUNT_NOT_FOUND", "That account number doesn't match an account at that bank.")
	errPaystackDown    = apierr.New(503, "PAYMENTS_UNAVAILABLE", "We can't reach the bank right now. Try again in a minute.")
	errWithdrawalGone  = apierr.NotFound("That withdrawal isn't here.")
)

// EmailQueue queues an email inside the caller's transaction.
type EmailQueue interface {
	EnqueueEmail(ctx context.Context, tx pgx.Tx, message mail.Message) error
}

// PayoutCodes are the email codes that protect a change of payout account.
type PayoutCodes interface {
	RequestPayoutCode(ctx context.Context, principal auth.Principal) (identity.CodeReceipt, error)
	CheckPayoutCode(ctx context.Context, principal auth.Principal, code string) (identity.PayoutCode, error)
}

type Options struct {
	Pool     *pgxpool.Pool
	Paystack *paystack.Client
	// Codes can also be connected later, with SetCodes.
	Codes  PayoutCodes
	Emails EmailQueue
	// PayoutFeeMultiple is Vera's withdrawal fee as a multiple of what
	// Paystack charges for the transfer (3: a ₦100 transfer costs ₦300).
	PayoutFeeMultiple int64
	// SettleAfter is how long after a date ends its money becomes available.
	SettleAfter time.Duration
	// PayoutHold is how long withdrawals wait after the payout account changes.
	PayoutHold time.Duration
}

type Service struct {
	pool        *pgxpool.Pool
	queries     *walletdb.Queries
	paystack    *paystack.Client
	codes       PayoutCodes
	emails      EmailQueue
	feeMultiple int64
	settleAfter time.Duration
	payoutHold  time.Duration
	now         func() time.Time

	banksMu      sync.Mutex
	banks        []paystack.Bank
	banksFetched time.Time
}

func NewService(opts Options) (*Service, error) {
	if opts.Pool == nil || opts.Paystack == nil || opts.Emails == nil {
		return nil, errors.New("wallet: pool, paystack and emails are required")
	}
	if opts.PayoutFeeMultiple < 1 || opts.SettleAfter < 0 || opts.PayoutHold < 0 {
		return nil, errors.New("wallet: the fee multiple must be at least 1, and the waits can't be negative")
	}
	return &Service{
		pool: opts.Pool, queries: walletdb.New(opts.Pool), paystack: opts.Paystack, codes: opts.Codes, emails: opts.Emails,
		feeMultiple: opts.PayoutFeeMultiple, settleAfter: opts.SettleAfter, payoutHold: opts.PayoutHold, now: time.Now,
	}, nil
}

// SetCodes connects the email codes that guard payout accounts. Accounts
// are made after the wallet (they ask it what blocks deletion), so this
// comes after construction.
func (s *Service) SetCodes(codes PayoutCodes) { s.codes = codes }

// ---- the wallet ----

type PayoutAccount struct {
	BankName    string `json:"bankName"`
	AccountName string `json:"accountName"`
	Last4       string `json:"accountLast4"`
	// WithdrawFrom is when withdrawals open after the account last changed.
	WithdrawFrom time.Time `json:"withdrawFrom"`
}

type PendingDate struct {
	EventID     string    `json:"eventId"`
	EventName   string    `json:"eventName"`
	DateID      string    `json:"dateId"`
	EndsAt      time.Time `json:"endsAt"`
	AmountKobo  int64     `json:"amountKobo"`
	AvailableAt time.Time `json:"availableAt"`
}

type Wallet struct {
	// PendingKobo is from dates not over yet (or only just over).
	PendingKobo int64 `json:"pendingKobo"`
	// AvailableKobo can be withdrawn. It can be below zero when refunds
	// came out of money that was already available; later sales make it up.
	AvailableKobo int64 `json:"availableKobo"`
	// InFlightKobo is on its way to the bank.
	InFlightKobo      int64          `json:"inFlightKobo"`
	Currency          string         `json:"currency"`
	Pending           []PendingDate  `json:"pending"`
	PayoutAccount     *PayoutAccount `json:"payoutAccount"`
	MinWithdrawalKobo int64          `json:"minWithdrawalKobo"`
}

// Summary is a person's wallet: balances, the dates their pending money
// comes from, and where withdrawals go. Two queries.
func (s *Service) Summary(ctx context.Context, principal auth.Principal) (Wallet, error) {
	row, err := s.queries.Wallet(ctx, principal.UserID)
	if err != nil {
		return Wallet{}, err
	}
	dates, err := s.queries.PendingByDate(ctx, principal.UserID)
	if err != nil {
		return Wallet{}, err
	}
	wallet := Wallet{
		PendingKobo: row.PendingKobo, AvailableKobo: row.AvailableKobo, InFlightKobo: row.InFlightKobo, Currency: "NGN",
		Pending: make([]PendingDate, 0, len(dates)), MinWithdrawalKobo: MinWithdrawalKobo,
	}
	for _, d := range dates {
		wallet.Pending = append(wallet.Pending, PendingDate{
			EventID: d.EventID, EventName: d.EventName, DateID: d.DateID, EndsAt: d.EndsAt,
			AmountKobo: d.AmountKobo, AvailableAt: d.EndsAt.Add(s.settleAfter),
		})
	}
	if row.BankName != nil {
		wallet.PayoutAccount = &PayoutAccount{
			BankName: *row.BankName, AccountName: deref(row.AccountName), Last4: deref(row.AccountLast4),
			WithdrawFrom: row.ChangedAt.Add(s.payoutHold),
		}
	}
	return wallet, nil
}

type Entry struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Label string `json:"label"`
	// Direction is in (money into the wallet), out, or move (between the
	// wallet's own balances, like pending becoming available).
	Direction    string    `json:"direction"`
	Balance      string    `json:"balance"` // the balance it changed: pending, available or in_flight
	AmountKobo   int64     `json:"amountKobo"`
	Currency     string    `json:"currency"`
	EventID      *string   `json:"eventId"`
	EventName    string    `json:"eventName,omitempty"`
	OrderID      *string   `json:"orderId"`
	WithdrawalID *string   `json:"withdrawalId"`
	CreatedAt    time.Time `json:"createdAt"`
}

type ActivityPage struct {
	Items []Entry `json:"items"`
	Next  string  `json:"next"`
}

var labels = map[string]string{
	"sale":                "Ticket sale",
	"stall_fee":           "Stall fee from a vendor",
	"stall_sale":          "Sold at your stall",
	"settlement":          "Ready to withdraw",
	"refund":              "Refunded to a buyer",
	"cancellation_cost":   "Paystack's fee on a refunded payment",
	"withdrawal":          "Withdrawal",
	"payout":              "Sent to your bank",
	"payout_fee":          "Withdrawal fee",
	"withdrawal_returned": "Withdrawal returned",
}

// Activity is what moved in and out of the wallet, newest first.
func (s *Service) Activity(ctx context.Context, principal auth.Principal, cursor string, limit int) (ActivityPage, error) {
	var before *int64
	if cursor != "" {
		id, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || id <= 0 {
			return ActivityPage{}, apierr.BadRequest("VALIDATION_FAILED", "That page link has expired. Start from the top.")
		}
		before = &id
	}
	limit = min(max(limit, 1), 100)
	rows, err := s.queries.Activity(ctx, walletdb.ActivityParams{UserID: principal.UserID, Before: before, Max: int32(limit) + 1}) // #nosec G115 -- 1..101
	if err != nil {
		return ActivityPage{}, err
	}
	page := ActivityPage{Items: make([]Entry, 0, len(rows))}
	for i, row := range rows {
		if i == limit {
			page.Next = strconv.FormatInt(rows[i-1].ID, 10)
			break
		}
		entry := Entry{
			ID: strconv.FormatInt(row.ID, 10), Kind: row.Kind, Label: labels[row.Kind], AmountKobo: row.AmountKobo,
			Currency: row.Currency, EventID: row.EventID, EventName: row.EventName, OrderID: row.OrderID,
			WithdrawalID: row.WithdrawalID, CreatedAt: row.CreatedAt,
		}
		switch {
		case row.FromMe && row.ToMe:
			entry.Direction, entry.Balance = "move", row.ToAccount
		case row.ToMe:
			entry.Direction, entry.Balance = "in", row.ToAccount
		default:
			entry.Direction, entry.Balance = "out", row.FromAccount
		}
		page.Items = append(page.Items, entry)
	}
	return page, nil
}

// Settle makes money from dates that have been over a while available.
// The worker runs it every few minutes.
func (s *Service) Settle(ctx context.Context) (int, error) {
	row, err := s.queries.SettleDue(ctx, s.settleAfter)
	if err != nil {
		return 0, err
	}
	if row.Orders > 0 {
		slog.InfoContext(ctx, "settled", "orders", row.Orders, "amountKobo", row.AmountKobo)
	}
	return int(row.Orders), nil
}

// ---- payout accounts ----

// Banks lists the banks money can be paid into, refreshed daily.
func (s *Service) Banks(ctx context.Context) ([]paystack.Bank, error) {
	s.banksMu.Lock()
	defer s.banksMu.Unlock()
	if s.banks != nil && s.now().Sub(s.banksFetched) < banksFor {
		return s.banks, nil
	}
	banks, err := s.paystack.Banks(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "listing banks", "error", err)
		if s.banks != nil {
			return s.banks, nil // yesterday's list beats none
		}
		return nil, errPaystackDown
	}
	slices.SortFunc(banks, func(a, b paystack.Bank) int { return strings.Compare(a.Name, b.Name) })
	s.banks, s.banksFetched = banks, s.now()
	return banks, nil
}

func (s *Service) bank(ctx context.Context, code string) (paystack.Bank, error) {
	banks, err := s.Banks(ctx)
	if err != nil {
		return paystack.Bank{}, err
	}
	i := slices.IndexFunc(banks, func(b paystack.Bank) bool { return b.Code == code })
	if i < 0 {
		return paystack.Bank{}, errUnknownBank
	}
	return banks[i], nil
}

type AccountInput struct {
	BankCode      string `json:"bankCode"`
	AccountNumber string `json:"accountNumber"`
	Code          string `json:"code"`
}

type ResolvedAccount struct {
	BankName    string `json:"bankName"`
	AccountName string `json:"accountName"`
}

// Resolve looks up the name on an account, so the person can check it's
// theirs before saving it.
func (s *Service) Resolve(ctx context.Context, in AccountInput) (ResolvedAccount, error) {
	if !accountNumberPattern.MatchString(in.AccountNumber) {
		return ResolvedAccount{}, errAccountNumber
	}
	bank, err := s.bank(ctx, in.BankCode)
	if err != nil {
		return ResolvedAccount{}, err
	}
	account, err := s.paystack.ResolveAccount(ctx, in.AccountNumber, bank.Code)
	if paystack.Refused(err) {
		return ResolvedAccount{}, errAccountNotFound
	}
	if err != nil {
		slog.ErrorContext(ctx, "resolving an account", "error", err)
		return ResolvedAccount{}, errPaystackDown
	}
	return ResolvedAccount{BankName: bank.Name, AccountName: account.AccountName}, nil
}

// RequestCode emails the code needed to change the payout account.
func (s *Service) RequestCode(ctx context.Context, principal auth.Principal) (identity.CodeReceipt, error) {
	return s.codes.RequestPayoutCode(ctx, principal)
}

// SetPayoutAccount saves where withdrawals go. It takes a code from the
// account's email, tells that inbox it happened, and holds withdrawals for
// a while, so someone who gets into an account can't quietly redirect and
// empty it.
// RemovePayoutAccount takes the payout account away. Money stays in the
// wallet until a new account is added. Not while a withdrawal is on its way.
func (s *Service) RemovePayoutAccount(ctx context.Context, principal auth.Principal) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	removed, err := s.queries.WithTx(tx).RemovePayoutAccount(ctx, principal.UserID)
	if err != nil {
		return err
	}
	if removed == 0 {
		if _, err := s.queries.GetPayoutAccount(ctx, principal.UserID); errors.Is(err, pgx.ErrNoRows) {
			return apierr.New(404, "NO_PAYOUT_ACCOUNT", "There's no payout account to remove.")
		}
		return apierr.Conflict("WITHDRAWAL_IN_PROGRESS", "A withdrawal to this account is on its way. Remove it once that's done.")
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: principal.UserID, Action: "wallet.payout_account.removed",
		SubjectType: "user", SubjectID: principal.UserID}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) SetPayoutAccount(ctx context.Context, principal auth.Principal, in AccountInput) (PayoutAccount, error) {
	if !accountNumberPattern.MatchString(in.AccountNumber) {
		return PayoutAccount{}, errAccountNumber
	}
	bank, err := s.bank(ctx, in.BankCode)
	if err != nil {
		return PayoutAccount{}, err
	}
	code, err := s.codes.CheckPayoutCode(ctx, principal, in.Code)
	if err != nil {
		return PayoutAccount{}, err
	}
	resolved, err := s.paystack.ResolveAccount(ctx, in.AccountNumber, bank.Code)
	if paystack.Refused(err) {
		return PayoutAccount{}, errAccountNotFound
	}
	if err != nil {
		slog.ErrorContext(ctx, "resolving an account", "error", err)
		return PayoutAccount{}, errPaystackDown
	}
	recipient, err := s.paystack.CreateRecipient(ctx, paystack.RecipientRequest{
		Type: "nuban", Name: resolved.AccountName, AccountNumber: in.AccountNumber, BankCode: bank.Code, Currency: "NGN",
	})
	if err != nil {
		slog.ErrorContext(ctx, "saving a transfer recipient", "error", err)
		return PayoutAccount{}, errPaystackDown
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PayoutAccount{}, err
	}
	defer tx.Rollback(ctx)
	if err := code.Use(ctx, tx); err != nil {
		return PayoutAccount{}, err
	}
	last4 := in.AccountNumber[len(in.AccountNumber)-4:]
	saved, err := s.queries.WithTx(tx).SavePayoutAccount(ctx, walletdb.SavePayoutAccountParams{
		UserID: principal.UserID, BankCode: bank.Code, BankName: bank.Name, AccountName: resolved.AccountName,
		AccountLast4: last4, RecipientCode: recipient.RecipientCode,
	})
	if err != nil {
		return PayoutAccount{}, err
	}
	holdHours := int(s.payoutHold.Hours())
	if err := s.emails.EnqueueEmail(ctx, tx, mail.PayoutAccountChanged(code.Email, bank.Name, last4, holdHours)); err != nil {
		return PayoutAccount{}, err
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: principal.UserID, Action: "wallet.payout_account.changed",
		SubjectType: "user", SubjectID: principal.UserID, Metadata: map[string]any{"bank": bank.Name, "last4": last4}}); err != nil {
		return PayoutAccount{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PayoutAccount{}, err
	}
	return PayoutAccount{BankName: saved.BankName, AccountName: saved.AccountName, Last4: saved.AccountLast4,
		WithdrawFrom: saved.ChangedAt.Add(s.payoutHold)}, nil
}

// ---- withdrawals ----

// TransferCost is what Paystack charges Vera to send an amount to a
// Nigerian bank: ₦10 up to ₦5,000, ₦25 up to ₦50,000, ₦50 above, plus the
// ₦50 stamp duty on ₦10,000 or more. https://paystack.com/pricing
func TransferCost(amountKobo int64) int64 {
	var cost int64
	switch {
	case amountKobo <= 500_000:
		cost = 1_000
	case amountKobo <= 5_000_000:
		cost = 2_500
	default:
		cost = 5_000
	}
	if amountKobo >= 1_000_000 {
		cost += 5_000
	}
	return cost
}

type Quote struct {
	AmountKobo int64 `json:"amountKobo"`
	FeeKobo    int64 `json:"feeKobo"`
	SentKobo   int64 `json:"sentKobo"`
}

// Quote is what withdrawing an amount costs and what arrives in the bank.
func (s *Service) Quote(amountKobo int64) (Quote, error) {
	if amountKobo < MinWithdrawalKobo || amountKobo > MaxWithdrawalKobo {
		return Quote{}, apierr.BadRequest("VALIDATION_FAILED",
			fmt.Sprintf("Withdraw between %s and %s at a time.", mail.Naira(MinWithdrawalKobo), mail.Naira(MaxWithdrawalKobo))).
			WithDetails(map[string]string{"field": "amountKobo"})
	}
	fee := TransferCost(amountKobo) * s.feeMultiple
	return Quote{AmountKobo: amountKobo, FeeKobo: fee, SentKobo: amountKobo - fee}, nil
}

type Withdrawal struct {
	ID          string     `json:"id"`
	Status      string     `json:"status"`
	AmountKobo  int64      `json:"amountKobo"`
	FeeKobo     int64      `json:"feeKobo"`
	SentKobo    int64      `json:"sentKobo"`
	Currency    string     `json:"currency"`
	BankName    string     `json:"bankName"`
	AccountName string     `json:"accountName"`
	Last4       string     `json:"accountLast4"`
	CreatedAt   time.Time  `json:"createdAt"`
	FinishedAt  *time.Time `json:"finishedAt"`
}

func present(w walletdb.Withdrawal) Withdrawal {
	return Withdrawal{
		ID: w.ID, Status: w.Status, AmountKobo: w.AmountKobo, FeeKobo: w.FeeKobo, SentKobo: w.SentKobo, Currency: w.Currency,
		BankName: w.BankName, AccountName: w.AccountName, Last4: w.AccountLast4, CreatedAt: w.CreatedAt, FinishedAt: w.FinishedAt,
	}
}

// Withdraw takes money from the available balance and queues it to the
// payout account; the worker sends it. Withdrawals from one wallet are
// taken one at a time, so two at once can't spend the same money, and the
// same Idempotency-Key gets the same withdrawal back.
func (s *Service) Withdraw(ctx context.Context, principal auth.Principal, amountKobo int64, idempotencyKey string) (Withdrawal, error) {
	quote, err := s.Quote(amountKobo)
	if err != nil {
		return Withdrawal{}, err
	}
	var key *string
	if idempotencyKey != "" {
		key = &idempotencyKey
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Withdrawal{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if err := queries.LockWallet(ctx, principal.UserID); err != nil {
		return Withdrawal{}, err
	}
	c, err := queries.WithdrawContext(ctx, walletdb.WithdrawContextParams{UserID: principal.UserID, IdempotencyKey: key})
	if err != nil {
		return Withdrawal{}, err
	}
	if c.ExistingID != "" {
		existing, err := queries.GetWithdrawal(ctx, walletdb.GetWithdrawalParams{ID: c.ExistingID, UserID: principal.UserID})
		if err != nil {
			return Withdrawal{}, err
		}
		return present(existing), nil
	}
	if c.RecipientCode == nil {
		return Withdrawal{}, errNoPayoutAccount
	}
	if opens := c.ChangedAt.Add(s.payoutHold); s.now().Before(opens) {
		return Withdrawal{}, apierr.Conflict("PAYOUT_ACCOUNT_NEW",
			fmt.Sprintf("Your payout account changed recently. Withdrawals open %s.", opens.In(lagos).Format("Mon 2 Jan at 3:04pm"))).
			WithDetails(map[string]string{"withdrawFrom": opens.UTC().Format(time.RFC3339)})
	}
	if amountKobo > c.AvailableKobo {
		return Withdrawal{}, errNotEnough
	}
	id, err := secure.NewUUID()
	if err != nil {
		return Withdrawal{}, err
	}
	created, err := queries.CreateWithdrawal(ctx, walletdb.CreateWithdrawalParams{
		UserID: principal.UserID, AmountKobo: quote.AmountKobo, FeeKobo: quote.FeeKobo, CostKobo: TransferCost(quote.AmountKobo),
		SentKobo: quote.SentKobo, RecipientCode: *c.RecipientCode, BankName: deref(c.BankName), AccountName: deref(c.AccountName),
		AccountLast4: deref(c.AccountLast4), Reference: "vera-wd-" + strings.ReplaceAll(id, "-", ""), IdempotencyKey: key,
	})
	if err != nil {
		return Withdrawal{}, err
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: principal.UserID, Action: "wallet.withdrawal.requested",
		SubjectType: "withdrawal", SubjectID: created.ID, Metadata: map[string]any{"amountKobo": created.AmountKobo, "feeKobo": created.FeeKobo}}); err != nil {
		return Withdrawal{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Withdrawal{}, err
	}
	return present(walletdb.Withdrawal(created)), nil
}

func (s *Service) Withdrawals(ctx context.Context, principal auth.Principal) ([]Withdrawal, error) {
	rows, err := s.queries.ListWithdrawals(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	out := make([]Withdrawal, 0, len(rows))
	for _, row := range rows {
		out = append(out, present(row))
	}
	return out, nil
}

func (s *Service) Withdrawal(ctx context.Context, principal auth.Principal, id string) (Withdrawal, error) {
	row, err := s.queries.GetWithdrawal(ctx, walletdb.GetWithdrawalParams{ID: id, UserID: principal.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Withdrawal{}, errWithdrawalGone
	}
	if err != nil {
		return Withdrawal{}, err
	}
	return present(row), nil
}

// SendWithdrawals sends queued withdrawals to Paystack and checks on ones
// Paystack is still working on. A transfer's reference never changes, and
// a transfer whose outcome is unknown is looked up before it is ever sent
// again, so money is never sent twice. The worker runs it every minute.
func (s *Service) SendWithdrawals(ctx context.Context) (int, error) {
	claimed, err := s.queries.ClaimWithdrawals(ctx)
	if err != nil {
		return 0, err
	}
	for _, w := range claimed {
		if w.Status == "sending" {
			s.check(ctx, w)
			continue
		}
		transfer, err := s.paystack.SendTransfer(ctx, paystack.TransferRequest{
			Source: "balance", AmountKobo: w.SentKobo, Recipient: w.RecipientCode, Reference: w.Reference,
			Reason: "Vera payout", Currency: w.Currency,
		})
		switch {
		case err == nil:
			s.apply(ctx, w.Reference, transfer.Status, transfer.TransferCode)
		case paystack.Refused(err):
			// Paystack said no. If it has the transfer after all (a retry
			// after a lost answer), go by that; otherwise try again later.
			if found, lookupErr := s.paystack.VerifyTransfer(ctx, w.Reference); lookupErr == nil {
				s.apply(ctx, w.Reference, found.Status, found.TransferCode)
				continue
			}
			slog.ErrorContext(ctx, "withdrawal refused by Paystack", "withdrawal", w.ID, "attempt", w.Attempts, "error", err)
			if w.Attempts >= maxSendAttempts {
				s.fail(ctx, w.Reference, err.Error())
			} else {
				s.record(ctx, "retrying", s.queries.WithdrawalRetry(ctx, walletdb.WithdrawalRetryParams{Reference: w.Reference, Error: err.Error()}))
			}
		default:
			// No answer: it may or may not have gone. Look it up next time
			// rather than sending again.
			slog.ErrorContext(ctx, "withdrawal outcome unknown", "withdrawal", w.ID, "error", err)
			s.record(ctx, "marking sending", s.queries.WithdrawalSending(ctx, walletdb.WithdrawalSendingParams{Reference: w.Reference}))
		}
	}
	return len(claimed), nil
}

// check looks up a transfer Paystack has (or may have) and goes by what it
// says. One Paystack has never heard of is sent again.
func (s *Service) check(ctx context.Context, w walletdb.Withdrawal) {
	transfer, err := s.paystack.VerifyTransfer(ctx, w.Reference)
	switch {
	case err == nil:
		s.apply(ctx, w.Reference, transfer.Status, transfer.TransferCode)
	case paystack.NotFound(err):
		s.record(ctx, "requeueing", s.queries.WithdrawalRetry(ctx, walletdb.WithdrawalRetryParams{Reference: w.Reference, Error: "Paystack had no record of it"}))
	default:
		slog.ErrorContext(ctx, "checking a withdrawal", "withdrawal", w.ID, "error", err)
	}
}

// TransferWebhook handles Paystack's transfer.* webhooks. What the webhook
// says is checked with Paystack before anything changes.
func (s *Service) TransferWebhook(ctx context.Context, event, reference string) error {
	if !strings.HasPrefix(reference, "vera-wd-") {
		return nil
	}
	transfer, err := s.paystack.VerifyTransfer(ctx, reference)
	if err != nil {
		return err // Paystack retries the webhook
	}
	s.apply(ctx, reference, transfer.Status, transfer.TransferCode)
	return nil
}

func (s *Service) apply(ctx context.Context, reference, status, transferCode string) {
	switch status {
	case "success":
		changed, err := s.queries.WithdrawalPaid(ctx, reference)
		s.record(ctx, "marking paid", err)
		if err == nil && changed > 0 {
			s.record(ctx, "auditing", audit.Record(ctx, s.pool, audit.Event{Action: "wallet.withdrawal.paid", SubjectType: "withdrawal", SubjectID: reference}))
		}
	case "failed", "reversed", "rejected", "abandoned", "blocked":
		s.fail(ctx, reference, "Paystack says the transfer "+status)
	case "otp":
		// The Paystack account asks for an OTP on every transfer, which
		// Vera can't give: turn that off in the Paystack dashboard.
		slog.ErrorContext(ctx, "Paystack wants an OTP for transfers; disable transfer OTPs", "reference", reference)
		s.fail(ctx, reference, "Paystack asked for an OTP")
	default: // pending, processing, queued, received
		var code *string
		if transferCode != "" {
			code = &transferCode
		}
		s.record(ctx, "marking sending", s.queries.WithdrawalSending(ctx, walletdb.WithdrawalSendingParams{Reference: reference, TransferCode: code}))
	}
}

func (s *Service) fail(ctx context.Context, reference, reason string) {
	changed, err := s.queries.WithdrawalFailed(ctx, walletdb.WithdrawalFailedParams{Reference: reference, Error: reason})
	s.record(ctx, "returning a withdrawal", err)
	if err == nil && changed > 0 {
		s.record(ctx, "auditing", audit.Record(ctx, s.pool, audit.Event{Action: "wallet.withdrawal.failed", SubjectType: "withdrawal",
			SubjectID: reference, Metadata: map[string]any{"reason": reason}}))
	}
}

// record logs a failed step of the sending job; the withdrawal is claimed
// for a while and picked up again after.
func (s *Service) record(ctx context.Context, step string, err error) {
	if err != nil {
		slog.ErrorContext(ctx, "withdrawal job: "+step, "error", err)
	}
}

var lagos = func() *time.Location {
	location, err := time.LoadLocation("Africa/Lagos")
	if err != nil {
		return time.FixedZone("WAT", 3600)
	}
	return location
}()

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
