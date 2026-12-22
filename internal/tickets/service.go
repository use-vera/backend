// Package tickets is buying tickets and holding them: checkout, Paystack,
// and the wallet.
//
// Speed comes from doing each step in as few round trips as possible:
// a checkout reads everything it needs in one query and takes seats in one
// statement; a paid order is confirmed in one transaction; the wallet is
// one read. Correctness comes from the database: seats can't be oversold
// (one conditional upsert under a row lock), a payment can't issue tickets
// twice (the order row is locked and its status checked), and a retried
// "Pay" returns the same order (an idempotency key per buyer).
package tickets

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/identity"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

const (
	maxPerOrder = 10
	// How long seats are held while someone pays, as in the first backend.
	holdFor = 30 * time.Minute
	// Unpaid checkouts one buyer may have open for one date at a time.
	maxOpenCheckouts = 3
)

var (
	errEventNotFound = apierr.New(404, "EVENT_NOT_FOUND", "We couldn't find that event.")
	errOrderNotFound = apierr.New(404, "ORDER_NOT_FOUND", "We couldn't find that order.")
	errSoldOut       = apierr.Conflict("SOLD_OUT", "There aren't enough of these tickets left.")
	errNoPayments    = apierr.New(503, "PAYMENTS_UNAVAILABLE", "Paying for tickets isn't available right now.")
)

type Service struct {
	pool       *pgxpool.Pool
	queries    *ticketsdb.Queries
	paystack   *payments.Gateway
	signer     *secure.Signer
	returnURLs []string
	emails     EmailQueue
	notifier   Notifier
	transfers  func(ctx context.Context, event, reference string) error
	featured   func(ctx context.Context, txn paystack.Transaction) error
	featuredAt string
	together   func(ctx context.Context, txn paystack.Transaction) error
	togetherAt string
	stalls     func(ctx context.Context, txn paystack.Transaction) error
	stallsAt   string
	orders     func(ctx context.Context, txn paystack.Transaction) error
	ordersAt   string
	now        func() time.Time
}

type Options struct {
	Pool       *pgxpool.Pool
	Paystack   *payments.Gateway
	TicketKey  ed25519.PrivateKey
	ReturnURLs []string
	// Emails sends receipts and waitlist news; the worker supplies it.
	Emails EmailQueue
	// Notifier puts news in people's inboxes and on their phones.
	Notifier Notifier
	// Transfers handles Paystack's transfer.* webhooks (payouts), which
	// arrive at the same address as payment webhooks.
	Transfers func(ctx context.Context, event, reference string) error
	// Featured handles payments for featured days (references starting
	// with FeaturedPrefix), which also arrive at the payment webhook.
	Featured       func(ctx context.Context, txn paystack.Transaction) error
	FeaturedPrefix string
	// Together handles friends paying a Together group's owner back
	// (references starting with TogetherPrefix).
	Together       func(ctx context.Context, txn paystack.Transaction) error
	TogetherPrefix string
	// Stalls handles vendors paying stall fees (references starting with
	// StallsPrefix).
	Stalls       func(ctx context.Context, txn paystack.Transaction) error
	StallsPrefix string
	// StallOrders handles people paying for orders at stalls (references
	// starting with StallOrdersPrefix).
	StallOrders       func(ctx context.Context, txn paystack.Transaction) error
	StallOrdersPrefix string
}

func NewService(options Options) (*Service, error) {
	signer, err := secure.NewSigner(options.TicketKey)
	if err != nil {
		return nil, err
	}
	return &Service{
		pool: options.Pool, queries: ticketsdb.New(options.Pool), paystack: options.Paystack,
		signer: signer, returnURLs: options.ReturnURLs, emails: options.Emails, notifier: options.Notifier, transfers: options.Transfers,
		featured: options.Featured, featuredAt: options.FeaturedPrefix,
		together: options.Together, togetherAt: options.TogetherPrefix,
		stalls: options.Stalls, stallsAt: options.StallsPrefix,
		orders: options.StallOrders, ordersAt: options.StallOrdersPrefix, now: time.Now,
	}, nil
}

// ---- confirming payment ----

// Verify asks Paystack about the buyer's payment and, if it went through,
// issues the tickets. Safe to call any number of times.
func (s *Service) Verify(ctx context.Context, buyer auth.Principal, orderID string) (Order, error) {
	order, err := s.Order(ctx, buyer, orderID)
	if err != nil {
		return Order{}, err
	}
	// Pending, or a hold that ran out (or was cancelled) where the money may
	// still have gone through: ask Paystack. Settled orders are final.
	if order.Payment == nil || (order.Status != "pending" && order.Status != "expired" && order.Status != "cancelled") {
		return order, nil
	}
	transaction, err := s.paystack.Verify(ctx, order.Payment.Reference)
	if err != nil {
		slog.ErrorContext(ctx, "verifying a Paystack payment failed", "order", orderID, "error", err)
		return Order{}, apierr.New(502, "PAYMENT_CHECK_FAILED", "We couldn't check the payment just now. Try again in a moment.")
	}
	if err := s.confirm(ctx, "verify", "transaction.verify", order.Payment.Reference, transaction); err != nil {
		return Order{}, err
	}
	return s.Order(ctx, buyer, orderID)
}

// Webhook handles a call from Paystack. A forged one is refused; a genuine
// one about something Vera doesn't recognise is acknowledged and recorded.
func (s *Service) Webhook(ctx context.Context, rawBody []byte, signature string) error {
	if !s.paystack.ValidSignature(rawBody, signature) {
		return apierr.Unauthorized("That isn't a genuine Paystack webhook.")
	}
	var hook paystack.Webhook
	if err := decodeWebhook(rawBody, &hook); err != nil {
		return apierr.BadRequest("INVALID_BODY", "That webhook couldn't be read.")
	}
	if strings.HasPrefix(hook.Event, "transfer.") && s.transfers != nil && hook.Data.Reference != "" {
		return s.transfers(ctx, hook.Event, hook.Data.Reference)
	}
	if hook.Event != "charge.success" || hook.Data.Reference == "" {
		return nil
	}
	s.paystack.Paid(ctx, hook.Data)
	if s.featured != nil && s.featuredAt != "" && strings.HasPrefix(hook.Data.Reference, s.featuredAt) {
		return s.featured(ctx, hook.Data)
	}
	if s.together != nil && s.togetherAt != "" && strings.HasPrefix(hook.Data.Reference, s.togetherAt) {
		return s.together(ctx, hook.Data)
	}
	if s.stalls != nil && s.stallsAt != "" && strings.HasPrefix(hook.Data.Reference, s.stallsAt) {
		return s.stalls(ctx, hook.Data)
	}
	if s.orders != nil && s.ordersAt != "" && strings.HasPrefix(hook.Data.Reference, s.ordersAt) {
		return s.orders(ctx, hook.Data)
	}
	return s.confirm(ctx, "webhook", hook.Event, hook.Data.Reference, hook.Data)
}

// confirm settles an order from what Paystack reported. Locking the order
// row makes the webhook and a verify arriving together safe: whichever is
// second sees the order already paid and stops. It is 6 round trips.
func (s *Service) confirm(ctx context.Context, source, eventType, reference string, txn paystack.Transaction) error {
	for attempt := 1; ; attempt++ {
		err := s.confirmOnce(ctx, source, eventType, reference, txn)
		if codeCollision(err) && attempt < codeAttempts {
			continue
		}
		return err
	}
}

func (s *Service) confirmOnce(ctx context.Context, source, eventType, reference string, txn paystack.Transaction) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	record := func(outcome string) error {
		amount, currency := txn.AmountKobo, txn.Currency
		return queries.RecordPaymentEvent(ctx, ticketsdb.RecordPaymentEventParams{
			Source: source, EventType: eventType, Reference: reference, Status: txn.Status,
			AmountKobo: &amount, Currency: &currency, Outcome: outcome,
		})
	}

	order, err := queries.LockOrderByReference(ctx, &reference)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := record("unknown_reference"); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}

	var outcome string
	switch {
	case order.Status == "paid" || order.Status == "refund_due":
		outcome = "already_settled"
	case txn.Status != "success":
		outcome = "not_paid"
	case txn.AmountKobo != order.TotalKobo || !strings.EqualFold(txn.Currency, order.Currency):
		// Money arrived, but not what was asked: no tickets, and it goes back.
		outcome = "amount_mismatch"
		if err := s.markRefundDue(ctx, queries, order, txn); err != nil {
			return err
		}
	default:
		if outcome, err = s.fulfil(ctx, tx, queries, order, txn); err != nil {
			return err
		}
	}
	if outcome == "issued" {
		// The sale goes into the wallet in the same statement that records it.
		amount, currency := txn.AmountKobo, txn.Currency
		err = queries.PostSale(ctx, ticketsdb.PostSaleParams{
			Source: source, EventType: eventType, Reference: reference, Status: txn.Status, AmountKobo: &amount, Currency: &currency,
			OrderID: order.ID, ProcessorFeeKobo: txn.ProcessorFee(),
		})
	} else {
		err = record(outcome)
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// fulfil turns a paid order into tickets (or a moved ticket, for an
// upgrade) in one all-or-nothing statement. If the hold had run out and
// what it held has since gone, the order is marked for a refund.
func (s *Service) fulfil(ctx context.Context, tx pgx.Tx, queries *ticketsdb.Queries, order ticketsdb.Order, txn paystack.Transaction) (string, error) {
	paidAt := txn.PaidAt
	if paidAt.IsZero() {
		paidAt = s.now()
	}
	var err error
	switch order.Kind {
	case "upgrade":
		_, err = queries.CompleteUpgrade(ctx, ticketsdb.CompleteUpgradeParams{OrderID: order.ID, PaidAt: paidAt})
	case "resale":
		var codes []string
		if codes, err = ticketCodes(1); err != nil {
			return "", err
		}
		var sale ticketsdb.CompleteResaleRow
		sale, err = queries.CompleteResale(ctx, ticketsdb.CompleteResaleParams{OrderID: order.ID, PaidAt: paidAt, Code: codes[0]})
		if err == nil {
			err = s.notify(ctx, tx, notify.Notification{
				UserID: sale.SellerID, ActorID: order.BuyerID, EventID: sale.EventID, Kind: notify.KindResaleSold,
				Title: "Your ticket sold for " + mail.Naira(sale.PriceKobo), Body: sale.BuyerName + " bought your ticket to " + sale.EventName + ".",
				Data: map[string]string{"ticketId": sale.TicketID},
			})
		}
	default:
		var codes []string
		if codes, err = ticketCodes(int(order.Quantity)); err != nil {
			return "", err
		}
		_, err = queries.CompletePaidOrder(ctx, ticketsdb.CompletePaidOrderParams{OrderID: order.ID, PaidAt: paidAt, Codes: codes})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "unfulfillable", s.markRefundDue(ctx, queries, order, txn)
	}
	if err != nil {
		return "", err
	}
	action := map[string]string{"purchase": "tickets.issued", "upgrade": "tickets.upgraded", "resale": "tickets.resold"}[order.Kind]
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: order.BuyerID, Action: action, SubjectType: "order", SubjectID: order.ID,
		Metadata: map[string]any{"quantity": order.Quantity, "totalKobo": order.TotalKobo},
	}); err != nil {
		return "", err
	}
	return "issued", nil
}

// markRefundDue records that money came in that can't become tickets. Seats
// still held for the order go back on sale.
func (s *Service) markRefundDue(ctx context.Context, queries *ticketsdb.Queries, order ticketsdb.Order, txn paystack.Transaction) error {
	return queries.MarkRefundDue(ctx, ticketsdb.MarkRefundDueParams{OrderID: order.ID, ProcessorFeeKobo: txn.ProcessorFee()})
}

// Cancel lets a buyer back out of a checkout they haven't paid for.
func (s *Service) Cancel(ctx context.Context, buyer auth.Principal, orderID string) (Order, error) {
	if _, err := s.queries.CancelOrder(ctx, ticketsdb.CancelOrderParams{ID: orderID, BuyerID: buyer.UserID}); err != nil {
		return Order{}, err
	}
	return s.Order(ctx, buyer, orderID)
}

// ExpireHolds gives back seats from checkouts that ran out of time. The
// worker runs it every minute.
func (s *Service) ExpireHolds(ctx context.Context) (int32, error) {
	// Accepted resale bids nobody paid for in time lapse here too.
	if err := s.queries.LapseResaleReservations(ctx); err != nil {
		return 0, err
	}
	return s.queries.ExpireOrders(ctx)
}

// ---- reading ----

type Payment struct {
	Reference        string  `json:"reference"`
	AuthorizationURL *string `json:"authorizationUrl"`
	AccessCode       *string `json:"accessCode"`
}

type Order struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	// Kind is "purchase", "upgrade" for moving a ticket to a better tier,
	// or "resale" for buying someone's ticket from them.
	Kind            string       `json:"kind"`
	UpgradeTicketID *string      `json:"upgradeTicketId,omitempty"`
	EventID         string       `json:"eventId"`
	EventName       string       `json:"eventName"`
	DateID          string       `json:"dateId"`
	StartsAt        time.Time    `json:"startsAt"`
	EndsAt          time.Time    `json:"endsAt"`
	TierID          string       `json:"tierId"`
	TierName        string       `json:"tierName"`
	Quantity        int16        `json:"quantity"`
	UnitPrice       Price        `json:"unitPrice"`
	AddOns          []OrderAddOn `json:"addOns"`
	AddOnsKobo      int64        `json:"addOnsKobo"`
	TotalKobo       int64        `json:"totalKobo"`
	Currency        string       `json:"currency"`
	Payment         *Payment     `json:"payment"`
	ExpiresAt       *time.Time   `json:"holdExpiresAt"`
	PaidAt          *time.Time   `json:"paidAt"`
	TicketIDs       []string     `json:"ticketIds"`
	CreatedAt       time.Time    `json:"createdAt"`
}

func (s *Service) Order(ctx context.Context, buyer auth.Principal, orderID string) (Order, error) {
	row, err := s.queries.GetOrder(ctx, ticketsdb.GetOrderParams{ID: orderID, BuyerID: buyer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, errOrderNotFound
	}
	if err != nil {
		return Order{}, err
	}
	order := Order{
		ID: row.ID, Status: row.Status, Kind: row.Kind, UpgradeTicketID: row.UpgradeTicketID, EventID: row.EventID,
		EventName: row.EventName, DateID: row.DateID, StartsAt: row.StartsAt, EndsAt: row.EndsAt, TierID: row.TierID,
		TierName: row.TierName, Quantity: row.Quantity,
		UnitPrice:  Price{BaseKobo: row.UnitBaseKobo, FeeKobo: row.UnitFeeKobo, DiscountKobo: row.UnitDiscountKobo, TotalKobo: row.UnitTotalKobo},
		AddOnsKobo: row.AddOnsKobo, TotalKobo: row.TotalKobo, Currency: row.Currency, PaidAt: row.PaidAt, TicketIDs: row.TicketIds,
		CreatedAt: row.CreatedAt,
	}
	if err := json.Unmarshal(row.AddOns, &order.AddOns); err != nil {
		return Order{}, fmt.Errorf("tickets: reading add-ons: %w", err)
	}
	if order.TicketIDs == nil {
		order.TicketIDs = []string{}
	}
	if row.PaymentReference != nil {
		order.Payment = &Payment{Reference: *row.PaymentReference, AuthorizationURL: row.AuthorizationUrl, AccessCode: row.AccessCode}
	}
	if row.Status == "pending" {
		order.ExpiresAt = &row.ExpiresAt
	}
	return order, nil
}

// ---- payment history ----

// OrderSummary is one payment in the buyer's history.
type OrderSummary struct {
	ID               string     `json:"id"`
	Status           string     `json:"status"`
	Kind             string     `json:"kind"`
	EventID          string     `json:"eventId"`
	EventName        string     `json:"eventName"`
	EventImageURL    string     `json:"eventImageUrl"`
	DateID           string     `json:"dateId"`
	StartsAt         time.Time  `json:"startsAt"`
	TierName         string     `json:"tierName"`
	Quantity         int16      `json:"quantity"`
	TotalKobo        int64      `json:"totalKobo"`
	Currency         string     `json:"currency"`
	PaymentReference *string    `json:"paymentReference"`
	PaidAt           *time.Time `json:"paidAt"`
	CreatedAt        time.Time  `json:"createdAt"`
}

type OrderPage struct {
	Items      []OrderSummary `json:"items"`
	NextCursor *string        `json:"nextCursor"`
}

var errBadCursor = apierr.BadRequest("VALIDATION_FAILED", "That page link isn't valid.")

// MyOrders is one page of the buyer's payments, newest first.
func (s *Service) MyOrders(ctx context.Context, buyer auth.Principal, rawCursor string, limit int32) (OrderPage, error) {
	params := ticketsdb.MyOrdersParams{BuyerID: buyer.UserID, RowLimit: limit + 1}
	if rawCursor != "" {
		at, id, err := cursor.Decode(rawCursor)
		if err != nil {
			return OrderPage{}, errBadCursor
		}
		params.BeforeAt, params.BeforeID = at, id
	}
	rows, err := s.queries.MyOrders(ctx, params)
	if err != nil {
		return OrderPage{}, err
	}
	page := OrderPage{Items: make([]OrderSummary, 0, len(rows))}
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next := cursor.Encode(last.CreatedAt, last.ID)
		page.NextCursor = &next
	}
	for _, row := range rows {
		page.Items = append(page.Items, OrderSummary{
			ID: row.ID, Status: row.Status, Kind: row.Kind, EventID: row.EventID, EventName: row.EventName,
			EventImageURL: row.EventImageUrl, DateID: row.DateID, StartsAt: row.StartsAt, TierName: row.TierName,
			Quantity: row.Quantity, TotalKobo: row.TotalKobo, Currency: row.Currency,
			PaymentReference: row.PaymentReference, PaidAt: row.PaidAt, CreatedAt: row.CreatedAt,
		})
	}
	return page, nil
}

var (
	errReceiptUnpaid  = apierr.New(http.StatusConflict, "ORDER_NOT_PAID", "A receipt comes once the order is paid.")
	errReceiptTooSoon = apierr.New(http.StatusTooManyRequests, "RECEIPT_RECENTLY_SENT", "We sent this receipt a moment ago. Check your inbox, or try again in a few minutes.")
)

// ResendReceipt emails the receipt for a paid order again. The worker sends
// it within a minute, the same way as the first one.
func (s *Service) ResendReceipt(ctx context.Context, buyer auth.Principal, orderID string) error {
	row, err := s.queries.ResendReceipt(ctx, ticketsdb.ResendReceiptParams{OrderID: orderID, BuyerID: buyer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errOrderNotFound
	}
	if err != nil {
		return err
	}
	switch {
	case row.Queued:
		return nil
	case row.Status != "paid":
		return errReceiptUnpaid
	case row.ReceiptSentAt == nil:
		// Still waiting for its first send: that one's on its way.
		return nil
	default:
		return errReceiptTooSoon
	}
}

// ---- handing over extras ----

type RedeemInput struct {
	OrderID   string `json:"orderId"`
	VariantID string `json:"variantId"`
	// How many to hand over now; 1 if not said.
	Quantity int `json:"quantity"`
}

type RedeemedAddOn struct {
	OrderID    string `json:"orderId"`
	VariantID  string `json:"variantId"`
	AddOnID    string `json:"addOnId"`
	Name       string `json:"name"`
	Variant    string `json:"variant"`
	Redemption string `json:"redemption"`
	Location   string `json:"location"`
	Quantity   int16  `json:"quantity"`
	Redeemed   int16  `json:"redeemed"`
}

var errAddOnNotFound = apierr.NotFound("We couldn't find that extra on this event.")

// RedeemAddOn marks extras as handed over, by the organizer or door staff.
// Never more than were bought.
func (s *Service) RedeemAddOn(ctx context.Context, staff auth.Principal, eventID string, in RedeemInput) (RedeemedAddOn, error) {
	quantity := in.Quantity
	if quantity == 0 {
		quantity = 1
	}
	if quantity < 1 || quantity > 200 {
		return RedeemedAddOn{}, invalid("quantity", "Hand over between 1 and 200.")
	}
	params := ticketsdb.RedeemAddOnParams{OrderID: in.OrderID, VariantID: in.VariantID, EventID: eventID, StaffID: staff.UserID, Quantity: int16(quantity)} // #nosec G115 -- 1..200
	row, err := s.queries.RedeemAddOn(ctx, params)
	if err == nil {
		return RedeemedAddOn{OrderID: row.OrderID, VariantID: row.VariantID, AddOnID: row.AddOnID, Name: row.Name, Variant: row.Variant,
			Redemption: row.Redemption, Location: row.Location, Quantity: row.Quantity, Redeemed: row.Redeemed}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return RedeemedAddOn{}, err
	}
	why, err := s.queries.ExplainRedeem(ctx, ticketsdb.ExplainRedeemParams{OrderID: in.OrderID, VariantID: in.VariantID, EventID: eventID, StaffID: staff.UserID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return RedeemedAddOn{}, errAddOnNotFound
	case err != nil:
		return RedeemedAddOn{}, err
	case why.Allowed == nil || !*why.Allowed:
		return RedeemedAddOn{}, apierr.Forbidden("Only the organizer and door staff can hand over extras.")
	case why.OrderStatus != "paid":
		return RedeemedAddOn{}, apierr.Conflict("ORDER_NOT_PAID", "This order isn't paid.")
	case why.DateStatus != "scheduled":
		return RedeemedAddOn{}, apierr.Conflict("DATE_CANCELLED", "This date was called off.")
	default:
		return RedeemedAddOn{}, apierr.Conflict("ALREADY_COLLECTED", "These have all been handed over already.")
	}
}

// Attendance tells ratings who went: someone who held a ticket for a date
// of the event that has ended. With check-in, a scanned ticket counts first.
func (s *Service) Attendance(ctx context.Context, userID, eventID string) (string, bool, error) {
	dateID, err := s.queries.Attended(ctx, ticketsdb.AttendedParams{UserID: userID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return dateID, err == nil, err
}

// DeletionBlockers stops an account being deleted while it holds tickets
// for dates to come, is part-way through paying, or has money in its wallet.
func (s *Service) DeletionBlockers(ctx context.Context, userID string) ([]identity.Blocker, error) {
	row, err := s.queries.TicketBlockers(ctx, userID)
	if err != nil {
		return nil, err
	}
	var blockers []identity.Blocker
	if row.UpcomingTickets > 0 {
		blockers = append(blockers, identity.Blocker{Code: "UPCOMING_TICKETS", Count: int(row.UpcomingTickets), Message: "Resell or send them, or they're lost."})
	}
	if row.PendingOrders > 0 {
		blockers = append(blockers, identity.Blocker{Code: "PURCHASE_IN_PROGRESS", Count: int(row.PendingOrders), Message: "Finish or cancel the checkout first."})
	}
	if row.WalletKobo > 0 {
		blockers = append(blockers, identity.Blocker{Code: "MONEY_IN_WALLET", Count: 1, Message: "Withdraw what's in your wallet first."})
	}
	if row.WithdrawalsOpen > 0 {
		blockers = append(blockers, identity.Blocker{Code: "WITHDRAWAL_IN_PROGRESS", Count: int(row.WithdrawalsOpen), Message: "Wait for your withdrawal to arrive."})
	}
	return blockers, nil
}

var _ events.Attendance = (*Service)(nil).Attendance
