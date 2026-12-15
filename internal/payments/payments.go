// Package payments is how everything in Vera that costs money gets paid
// for: how the buyer wants to pay, the cards they chose to keep, and
// charging one of those without leaving the app. Paystack does the paying;
// each feature still decides its own price and what being paid means.
package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/payments/paymentsdb"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/secure"
)

// channels are the ways to pay a buyer can pick, and Paystack's names for
// them. Each opens Paystack straight on that way.
var channels = map[string]string{"card": "card", "transfer": "bank_transfer", "ussd": "ussd", "bank": "bank"}

// Methods is their order on screen.
var Methods = []string{"card", "transfer", "bank", "ussd"}

var (
	errCardNotFound  = apierr.New(404, "CARD_NOT_FOUND", "That card isn't saved any more. Pick another way to pay.")
	errCardExpired   = apierr.Conflict("CARD_EXPIRED", "That card has expired. Pick another way to pay.")
	errDeclined      = apierr.New(402, "CARD_DECLINED", "Your bank declined that card. Nothing was charged; try another way to pay.")
	errAmountChanged = apierr.Conflict("AMOUNT_CHANGED", "The total isn't what you were shown, so nothing was charged. Check it and try again.")
	errStart         = apierr.New(502, "PAYMENT_START_FAILED", "We couldn't start the payment. Nothing was charged; try again.")
	uuidLike         = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	fourDigits       = regexp.MustCompile(`^[0-9]{4}$`)
)

// Choice is how a buyer wants to pay. Empty leaves it to Paystack's page.
type Choice struct {
	// Method is card, transfer, bank or ussd.
	Method string `json:"method"`
	// CardID charges a saved card instead.
	CardID string `json:"cardId"`
	// AmountKobo is the total the buyer was shown. A saved card is charged on
	// the spot, so it's only charged for exactly that.
	AmountKobo int64 `json:"amountKobo"`
	// SaveCard keeps the card they're about to pay with, for next time.
	SaveCard bool `json:"saveCard"`
}

// Given reports whether the buyer chose anything.
func (c Choice) Given() bool { return c.Method != "" || c.CardID != "" }

// Gateway is Paystack with Vera's saved cards. Features use it in place of
// the plain client; Verify also keeps the card when the buyer asked.
type Gateway struct {
	*paystack.Client
	pool       *pgxpool.Pool
	queries    *paymentsdb.Queries
	cipher     *secure.FieldCipher
	savedCards bool
	now        func() time.Time
}

// NewGateway: savedCards off hides and refuses them, for a Paystack
// account that can't charge cards again yet.
func NewGateway(client *paystack.Client, pool *pgxpool.Pool, cipher *secure.FieldCipher, savedCards bool) *Gateway {
	return &Gateway{Client: client, pool: pool, queries: paymentsdb.New(pool), cipher: cipher, savedCards: savedCards, now: time.Now}
}

// Request is a payment to start.
type Request struct {
	UserID string
	paystack.InitializeRequest
	Choice Choice
}

// Started is a payment under way. One of three things is true:
// AuthorizationURL is set, and the buyer finishes there; Settled is set,
// and a saved card has been charged; or neither is, and Paystack hasn't
// said how the charge went yet, so it has to be checked (Verify, or the
// webhook) and must not be given up on.
type Started struct {
	AuthorizationURL *string
	AccessCode       *string
	Settled          *paystack.Transaction
}

// Check refuses a choice that can't work, before anything is held for it.
func (g *Gateway) Check(ctx context.Context, userID string, choice Choice) error {
	if choice.CardID != "" {
		_, err := g.token(ctx, userID, choice.CardID)
		return err
	}
	if _, known := channels[choice.Method]; choice.Method != "" && !known {
		return apierr.BadRequest("VALIDATION_FAILED", "Pay by card, transfer, bank or ussd.").WithDetails(map[string]string{"field": "payWith"})
	}
	return nil
}

// Start begins a payment the way the buyer chose. The caller must already
// have stored the reference: a saved card is charged here and now, and the
// webhook can arrive before this returns. An error means nothing was
// charged, and is fit to show the buyer.
func (g *Gateway) Start(ctx context.Context, in Request) (Started, error) {
	if err := g.Check(ctx, in.UserID, in.Choice); err != nil {
		return Started{}, err
	}
	if in.Choice.CardID != "" {
		return g.chargeSaved(ctx, in)
	}
	if in.Choice.Method != "" {
		in.Channels = []string{channels[in.Choice.Method]}
	}
	if in.Choice.SaveCard && in.Choice.Method == "card" && g.savedCards {
		if err := g.queries.AskToSaveCard(ctx, paymentsdb.AskToSaveCardParams{Reference: in.Reference, UserID: in.UserID, Email: in.Email}); err != nil {
			// Not worth losing the sale over.
			slog.ErrorContext(ctx, "noting a card to save", "reference", in.Reference, "error", err)
		}
	}
	started, err := g.Initialize(ctx, in.InitializeRequest)
	if err != nil {
		slog.ErrorContext(ctx, "starting a Paystack payment failed", "reference", in.Reference, "error", err)
		return Started{}, errStart
	}
	return Started{AuthorizationURL: &started.AuthorizationURL, AccessCode: &started.AccessCode}, nil
}

func (g *Gateway) chargeSaved(ctx context.Context, in Request) (Started, error) {
	card, err := g.token(ctx, in.UserID, in.Choice.CardID)
	if err != nil {
		return Started{}, err
	}
	if in.Choice.AmountKobo != in.AmountKobo {
		return Started{}, errAmountChanged.WithDetails(map[string]int64{"amountKobo": in.AmountKobo})
	}
	metadata, err := json.Marshal(in.Metadata)
	if err != nil {
		return Started{}, err
	}
	txn, err := g.ChargeAuthorization(ctx, paystack.ChargeRequest{AuthorizationCode: card.Code, Email: card.Email, AmountKobo: in.AmountKobo,
		Currency: in.Currency, Reference: in.Reference, Metadata: string(metadata)})
	if err != nil {
		if paystack.Refused(err) {
			var answer *paystack.APIError
			if errors.As(err, &answer) && (answer.StatusCode == 401 || answer.StatusCode == 403 || answer.StatusCode == 429) {
				// Vera's own trouble with Paystack, not the buyer's card.
				slog.ErrorContext(ctx, "Paystack wouldn't take a saved card charge", "reference", in.Reference, "error", err)
				return Started{}, errStart
			}
			slog.WarnContext(ctx, "a saved card was refused", "reference", in.Reference, "error", err)
			return Started{}, errDeclined
		}
		// No answer: it may well have gone through. Never call this a failure.
		slog.ErrorContext(ctx, "no answer charging a saved card", "reference", in.Reference, "error", err)
		return Started{}, nil
	}
	if err := audit.Record(ctx, g.pool, audit.Event{ActorID: in.UserID, Action: "card.charged", SubjectType: "card", SubjectID: in.Choice.CardID,
		Metadata: map[string]any{"reference": in.Reference, "amountKobo": in.AmountKobo, "status": txn.Status}}); err != nil {
		slog.ErrorContext(ctx, "recording a saved card charge", "reference", in.Reference, "error", err)
	}
	switch {
	case txn.Paused && txn.AuthorizationURL != "":
		return Started{AuthorizationURL: &txn.AuthorizationURL}, nil
	case txn.Status == "success":
		if err := g.queries.CardUsed(ctx, in.Choice.CardID); err != nil {
			slog.ErrorContext(ctx, "marking a card used", "error", err)
		}
		return Started{Settled: &txn}, nil
	case txn.Status == "failed" || txn.Status == "abandoned" || txn.Status == "reversed":
		slog.InfoContext(ctx, "a saved card was declined", "reference", in.Reference, "reason", txn.GatewayResponse)
		return Started{}, errDeclined
	}
	return Started{}, nil // still going through
}

// Verify asks Paystack about a payment, and keeps its card if asked to.
func (g *Gateway) Verify(ctx context.Context, reference string) (paystack.Transaction, error) {
	txn, err := g.Client.Verify(ctx, reference)
	if err == nil {
		g.Paid(ctx, txn)
	}
	return txn, err
}

// Paid looks at a payment Paystack reported, and keeps its card if the
// buyer asked. Saving a card never gets in the way of the payment itself.
func (g *Gateway) Paid(ctx context.Context, txn paystack.Transaction) {
	// Only a card that can be charged again is worth a look: transfers, USSD
	// and one-time cards cost no queries here.
	if txn.Status != "success" || !g.savedCards || !txn.Authorization.Reusable || txn.Authorization.Channel != "card" {
		return
	}
	if asked, err := g.queries.AskedToSave(ctx, txn.Reference); err != nil {
		slog.ErrorContext(ctx, "looking for a card to save", "reference", txn.Reference, "error", err)
		return
	} else if !asked {
		return
	}
	if err := g.keepCard(ctx, txn); err != nil {
		slog.ErrorContext(ctx, "saving a card", "reference", txn.Reference, "error", err)
	}
}

func (g *Gateway) keepCard(ctx context.Context, txn paystack.Transaction) error {
	tx, err := g.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := g.queries.WithTx(tx)
	asked, err := queries.TakeSaveRequest(ctx, txn.Reference)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // nobody asked, or it's already saved
	}
	if err != nil {
		return err
	}
	a := txn.Authorization
	month, monthErr := strconv.ParseInt(strings.TrimSpace(a.ExpMonth), 10, 16)
	year, yearErr := strconv.ParseInt(strings.TrimSpace(a.ExpYear), 10, 16)
	if a.Code == "" || a.Signature == "" || !fourDigits.MatchString(a.Last4) || monthErr != nil || yearErr != nil {
		// Not enough to charge it by; the request is simply done with.
		return tx.Commit(ctx)
	}
	id, err := queries.CardBySignature(ctx, paymentsdb.CardBySignatureParams{UserID: asked.UserID, Signature: a.Signature})
	known := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if !known {
		if id, err = secure.NewUUID(); err != nil {
			return err
		}
	}
	sealed, err := g.seal(id, token{Code: a.Code, Email: asked.Email})
	if err != nil {
		return err
	}
	brand, bank := strings.ToLower(strings.TrimSpace(a.Brand)), strings.TrimSpace(a.Bank)
	if known {
		err = queries.RefreshCard(ctx, paymentsdb.RefreshCardParams{ID: id, TokenSealed: sealed, Brand: brand, ExpMonth: int16(month), ExpYear: int16(year), Bank: bank})
	} else {
		err = queries.SaveCard(ctx, paymentsdb.SaveCardParams{ID: id, UserID: asked.UserID, Signature: a.Signature, TokenSealed: sealed, Brand: brand,
			Last4: a.Last4, ExpMonth: int16(month), ExpYear: int16(year), Bank: bank})
	}
	if err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Event{ActorID: asked.UserID, Action: "card.saved", SubjectType: "card", SubjectID: id}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- Saved cards ----

// token is what charges a card again. It's only ever stored sealed.
type token struct {
	Code  string `json:"code"`
	Email string `json:"email"`
}

func sealContext(cardID string) string { return "saved_cards.token:" + cardID }

func (g *Gateway) seal(cardID string, t token) (string, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return g.cipher.Encrypt(string(raw), sealContext(cardID))
}

func (g *Gateway) open(cardID, sealed string) (token, error) {
	var t token
	raw, err := g.cipher.Decrypt(sealed, sealContext(cardID))
	if err != nil {
		return t, fmt.Errorf("payments: opening card %s: %w", cardID, err)
	}
	return t, json.Unmarshal([]byte(raw), &t)
}

func (g *Gateway) token(ctx context.Context, userID, cardID string) (token, error) {
	if !g.savedCards || !uuidLike.MatchString(cardID) {
		return token{}, errCardNotFound
	}
	card, err := g.queries.SavedCard(ctx, paymentsdb.SavedCardParams{ID: cardID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return token{}, errCardNotFound
	}
	if err != nil {
		return token{}, err
	}
	if g.expired(card.ExpMonth, card.ExpYear) {
		return token{}, errCardExpired
	}
	return g.open(cardID, card.TokenSealed)
}

// expired: a card works to the end of its month.
func (g *Gateway) expired(month, year int16) bool {
	return !g.now().Before(time.Date(int(year), time.Month(month)+1, 1, 0, 0, 0, 0, time.UTC))
}

type Card struct {
	ID       string `json:"id"`
	Brand    string `json:"brand"`
	Last4    string `json:"last4"`
	ExpMonth int16  `json:"expMonth"`
	ExpYear  int16  `json:"expYear"`
	Bank     string `json:"bank"`
	Expired  bool   `json:"expired"`
}

// Options is what someone can pay with: their cards, most recent first,
// and the other ways.
type Options struct {
	Cards       []Card   `json:"cards"`
	Methods     []string `json:"methods"`
	CanSaveCard bool     `json:"canSaveCard"`
}

func (g *Gateway) Options(ctx context.Context, userID string) (Options, error) {
	out := Options{Cards: []Card{}, Methods: slices.Clone(Methods), CanSaveCard: g.savedCards}
	if !g.savedCards {
		return out, nil
	}
	rows, err := g.queries.SavedCards(ctx, userID)
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		out.Cards = append(out.Cards, Card{ID: r.ID, Brand: r.Brand, Last4: r.Last4, ExpMonth: r.ExpMonth, ExpYear: r.ExpYear, Bank: r.Bank, Expired: g.expired(r.ExpMonth, r.ExpYear)})
	}
	return out, nil
}

// Remove forgets a card here, then tells Paystack to as well.
func (g *Gateway) Remove(ctx context.Context, userID, cardID string) error {
	sealed, err := g.queries.RemoveCard(ctx, paymentsdb.RemoveCardParams{ID: cardID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errCardNotFound
	}
	if err != nil {
		return err
	}
	if err := audit.Record(ctx, g.pool, audit.Event{ActorID: userID, Action: "card.removed", SubjectType: "card", SubjectID: cardID}); err != nil {
		slog.ErrorContext(ctx, "recording a removed card", "card", cardID, "error", err)
	}
	// Without its token Vera can't charge it whatever Paystack answers.
	if t, err := g.open(cardID, sealed); err != nil {
		slog.ErrorContext(ctx, "opening a removed card", "card", cardID, "error", err)
	} else if err := g.DeactivateAuthorization(ctx, t.Code); err != nil {
		slog.WarnContext(ctx, "Paystack didn't deactivate a removed card", "card", cardID, "error", err)
	}
	return nil
}

// ForgetOldRequests drops requests to save a card from payments that never
// happened. The worker runs it.
func (g *Gateway) ForgetOldRequests(ctx context.Context) (int, error) {
	n, err := g.queries.ForgetOldSaveRequests(ctx)
	return int(n), err
}
