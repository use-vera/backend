package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

// ---- pricing ----

// Price is one item's price, worked out here and never taken from a client.
type Price struct {
	BaseKobo     int64 `json:"baseKobo"`
	FeeKobo      int64 `json:"feeKobo"`
	DiscountKobo int64 `json:"discountKobo"`
	TotalKobo    int64 `json:"totalKobo"`
}

// promo is a code's discount, as it applies to one kind of item.
type promo struct {
	kind  string // percent or fixed
	value int64
}

// priceItem applies a discount and Vera's fee. The fee is worked out on the
// full price, so a promo code never costs Vera anything: the discount comes
// out of the organizer's share, and never past it (the organizer can't end
// up owing on a sale). The fee is added on top when the organizer passes
// it on, and comes out of their share when they absorb it.
// feeRule is Vera's cut of one item: a percentage plus a fixed amount.
// Tickets carry the fixed part; extras sold with them don't.
type feeRule struct {
	bps  int32
	flat int64
}

func ticketFee(bps int32, flat int64) feeRule { return feeRule{bps: bps, flat: flat} }
func addOnFee(bps int32) feeRule              { return feeRule{bps: bps} }

func priceItem(baseKobo int64, rule feeRule, feeMode string, discount *promo) Price {
	var fee int64
	if baseKobo > 0 {
		fee = (baseKobo*int64(rule.bps)+5000)/10000 + rule.flat
		// When the organizer absorbs the fee it can't be more than the
		// price: a very cheap ticket earns them nothing rather than less.
		if feeMode != "passed_on" {
			fee = min(fee, baseKobo)
		}
	}
	var off int64
	if discount != nil {
		if discount.kind == "percent" {
			off = (baseKobo*discount.value + 50) / 100
		} else {
			off = discount.value
		}
		ceiling := baseKobo
		if feeMode != "passed_on" {
			ceiling = baseKobo - fee
		}
		off = max(min(off, ceiling), 0)
	}
	total := baseKobo - off
	if feeMode == "passed_on" {
		total += fee
	}
	return Price{BaseKobo: baseKobo, FeeKobo: fee, DiscountKobo: off, TotalKobo: total}
}

// ---- checkout ----

type AddOnChoice struct {
	VariantID string `json:"variantId"`
	Quantity  int    `json:"quantity"`
}

type CheckoutInput struct {
	DateID       string        `json:"dateId"`
	TierID       string        `json:"tierId"`
	Quantity     int           `json:"quantity"`
	AttendeeName string        `json:"attendeeName"`
	PromoCode    string        `json:"promoCode"`
	AddOns       []AddOnChoice `json:"addOns"`
	// ReturnURL is where Paystack sends the buyer after paying. It must be
	// one of the server's allowed return addresses; the first is the default.
	ReturnURL string `json:"returnUrl"`
	// PayWith is how they want to pay; left out, Paystack's page asks.
	PayWith        payments.Choice `json:"payWith"`
	IdempotencyKey string          `json:"-"`
}

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

func (s *Service) returnURL(requested string) (string, error) {
	if requested == "" {
		if len(s.returnURLs) == 0 {
			return "", nil
		}
		return s.returnURLs[0], nil
	}
	if slices.Contains(s.returnURLs, requested) {
		return requested, nil
	}
	return "", invalid("returnUrl", "That return address isn't one Vera allows.")
}

func newReference() (string, error) {
	code, err := secure.RandomCode(10)
	if err != nil {
		return "", err
	}
	return "VRA-" + code, nil
}

func ticketCodes(n int) ([]string, error) {
	codes := make([]string, n)
	for i := range codes {
		code, err := secure.RandomCode(5)
		if err != nil {
			return nil, err
		}
		codes[i] = code
	}
	return codes, nil
}

func isUnique(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && (constraint == "" || pgErr.ConstraintName == constraint)
}

// Two ticket codes colliding is a 1-in-a-trillion event; when it happens
// the whole statement is simply run again with fresh codes.
const codeAttempts = 3

func codeCollision(err error) bool { return isUnique(err, "tickets_code_key") }

var (
	errPromoInvalid = apierr.BadRequest("PROMO_INVALID", "That code doesn't work for this event.")
	errPromoUsedUp  = apierr.Conflict("PROMO_USED_UP", "That code has been used up.")
	errPromoLimit   = apierr.Conflict("PROMO_LIMIT", "You've already used that code as many times as it allows.")
	errAddOnSoldOut = apierr.Conflict("ADD_ON_SOLD_OUT", "One of your extras has sold out.")
)

type checkoutAddOn struct {
	VariantID    string `json:"variantId"`
	AddOnID      string `json:"addOnId"`
	Name         string `json:"name"`
	Variant      string `json:"variant"`
	PriceKobo    int64  `json:"priceKobo"`
	MaxPerTicket int    `json:"maxPerTicket"`
}

type addOnLine struct {
	VariantID     string `json:"variant_id"`
	AddOnID       string `json:"add_on_id"`
	Quantity      int    `json:"quantity"`
	UnitBase      int64  `json:"unit_base_kobo"`
	UnitFee       int64  `json:"unit_fee_kobo"`
	UnitDiscount  int64  `json:"unit_discount_kobo"`
	UnitTotal     int64  `json:"unit_total_kobo"`
	name, variant string
}

// OrderAddOn is an extra on an order, as the buyer sees it.
type OrderAddOn struct {
	VariantID string `json:"variantId"`
	AddOnID   string `json:"addOnId"`
	Name      string `json:"name"`
	Variant   string `json:"variant,omitempty"`
	Quantity  int    `json:"quantity"`
	UnitPrice Price  `json:"unitPrice"`
}

// promoFor checks a promo code against the buyer and the clock.
func promoFor(c ticketsdb.CheckoutContextRow, code string, now time.Time) (*string, *promo, string, error) {
	if code == "" {
		return nil, nil, "", nil
	}
	if c.PromoID == nil || c.PromoActive == nil || !*c.PromoActive || (c.PromoEndsAt != nil && !now.Before(*c.PromoEndsAt)) {
		return nil, nil, "", errPromoInvalid
	}
	if *c.MaxUses > 0 && *c.PromoUses >= *c.MaxUses {
		return nil, nil, "", errPromoUsedUp
	}
	if c.PromoUsesByBuyer >= int32(*c.PerUserLimit) {
		return nil, nil, "", errPromoLimit
	}
	return c.PromoID, &promo{kind: *c.DiscountType, value: *c.DiscountValue}, *c.AppliesTo, nil
}

func cleanInput(in *CheckoutInput) error {
	if in.Quantity == 0 {
		in.Quantity = 1
	}
	if in.Quantity < 1 || in.Quantity > maxPerOrder {
		return invalid("quantity", "Buy 1 to 10 tickets at a time.")
	}
	in.AttendeeName = strings.TrimSpace(in.AttendeeName)
	if utf8.RuneCountInString(in.AttendeeName) > 140 || strings.ContainsRune(in.AttendeeName, 0) {
		return invalid("attendeeName", "That name is too long.")
	}
	in.PromoCode = strings.ToUpper(strings.TrimSpace(in.PromoCode))
	if len(in.PromoCode) > 24 {
		return errPromoInvalid
	}
	if len(in.AddOns) > 20 {
		return invalid("addOns", "Up to 20 different extras.")
	}
	seen := map[string]bool{}
	for i := range in.AddOns {
		in.AddOns[i].VariantID = strings.ToLower(in.AddOns[i].VariantID)
		if !uuidLike.MatchString(in.AddOns[i].VariantID) || seen[in.AddOns[i].VariantID] {
			return invalid("addOns", "That extra isn't part of this event.")
		}
		seen[in.AddOns[i].VariantID] = true
		if in.AddOns[i].Quantity == 0 {
			in.AddOns[i].Quantity = 1
		}
		if in.AddOns[i].Quantity < 1 || in.AddOns[i].Quantity > 200 {
			return invalid("addOns", "Pick a sensible number of each extra.")
		}
	}
	return nil
}

// Checkout starts a purchase. Free tickets are issued at once. Paid ones
// hold the seats for 30 minutes and return Paystack's checkout to pay in.
//
// A plain checkout is 2 round trips: one read, then one statement that
// takes the seats, records the order, issues the tickets and writes the
// audit row. With a promo code or extras it is 4 (that statement in a
// transaction). Paid ones add one write and the call to Paystack.
func (s *Service) Checkout(ctx context.Context, buyer auth.Principal, eventID string, in CheckoutInput) (Order, error) {
	if err := cleanInput(&in); err != nil {
		return Order{}, err
	}
	var key, code *string
	if in.IdempotencyKey != "" {
		key = &in.IdempotencyKey
	}
	if in.PromoCode != "" {
		code = &in.PromoCode
	}
	variantIDs := make([]string, len(in.AddOns))
	for i, choice := range in.AddOns {
		variantIDs[i] = choice.VariantID
	}
	lookup := ticketsdb.CheckoutContextParams{
		EventID: eventID, DateID: in.DateID, TierID: in.TierID, BuyerID: buyer.UserID, IdempotencyKey: key,
		PromoCode: code, VariantIds: variantIDs,
	}
	c, err := s.queries.CheckoutContext(ctx, lookup)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, errEventNotFound
	}
	if err != nil {
		return Order{}, err
	}
	// The same "Pay" again: the same order, not a second one.
	if c.ExistingOrderID != "" {
		return s.Order(ctx, buyer, c.ExistingOrderID)
	}
	if c.OpenCheckouts >= maxOpenCheckouts {
		return Order{}, apierr.Conflict("TOO_MANY_CHECKOUTS", "You already have checkouts open for this date. Pay for one or let it go first.")
	}
	now := s.now()
	if err := saleOpen(c, now); err != nil {
		return Order{}, err
	}

	promoID, discount, appliesTo, err := promoFor(c, in.PromoCode, now)
	if err != nil {
		return Order{}, err
	}
	ticketDiscount, addOnDiscount := discount, (*promo)(nil)
	if appliesTo == "addons" {
		ticketDiscount, addOnDiscount = nil, discount
	}
	price := priceItem(c.PriceKobo, ticketFee(c.PlatformFeeBps, c.PlatformFeeFlatKobo), c.FeeMode, ticketDiscount)

	var known []checkoutAddOn
	if err := json.Unmarshal(c.AddOns, &known); err != nil {
		return Order{}, fmt.Errorf("tickets: reading add-ons: %w", err)
	}
	lines := make([]addOnLine, 0, len(in.AddOns))
	perAddOn := map[string]int{}
	var addOnsKobo int64
	veraFee := price.FeeKobo * int64(in.Quantity)
	for _, choice := range in.AddOns {
		i := slices.IndexFunc(known, func(k checkoutAddOn) bool { return k.VariantID == choice.VariantID })
		if i < 0 {
			return Order{}, invalid("addOns", "That extra isn't part of this event.")
		}
		k := known[i]
		perAddOn[k.AddOnID] += choice.Quantity
		if perAddOn[k.AddOnID] > k.MaxPerTicket*in.Quantity {
			return Order{}, invalid("addOns", fmt.Sprintf("Up to %d %s per ticket.", k.MaxPerTicket, k.Name))
		}
		unit := priceItem(k.PriceKobo, addOnFee(c.PlatformFeeBps), c.FeeMode, addOnDiscount)
		lines = append(lines, addOnLine{
			VariantID: k.VariantID, AddOnID: k.AddOnID, Quantity: choice.Quantity,
			UnitBase: unit.BaseKobo, UnitFee: unit.FeeKobo, UnitDiscount: unit.DiscountKobo, UnitTotal: unit.TotalKobo,
			name: k.Name, variant: k.Variant,
		})
		addOnsKobo += unit.TotalKobo * int64(choice.Quantity)
		veraFee += unit.FeeKobo * int64(choice.Quantity)
	}
	encodedLines, _ := json.Marshal(lines) // plain structs; can't fail

	total := price.TotalKobo*int64(in.Quantity) + addOnsKobo
	params := ticketsdb.PlaceOrderParams{
		BuyerID: buyer.UserID, EventID: c.EventID, DateID: c.DateID, TierID: c.TierID, Quantity: int32(in.Quantity), // #nosec G115 -- 1..10
		Kind: "purchase", UnitBaseKobo: price.BaseKobo, UnitFeeKobo: price.FeeKobo, UnitDiscountKobo: price.DiscountKobo,
		UnitTotalKobo: price.TotalKobo, AddOnsKobo: addOnsKobo, TotalKobo: total, VeraFeeKobo: veraFee, FeeMode: c.FeeMode, PlatformFeeBps: c.PlatformFeeBps,
		Currency: c.Currency, AttendeeName: in.AttendeeName, IdempotencyKey: key, PromoCodeID: promoID,
		AddOns: encodedLines, Sell: total == 0, ExpiresAt: now, Codes: []string{},
	}
	order := Order{
		Status: "paid", EventID: c.EventID, EventName: c.EventName, DateID: c.DateID, StartsAt: c.StartsAt, EndsAt: c.EndsAt,
		TierID: c.TierID, TierName: c.TierName, Kind: "purchase", Quantity: int16(in.Quantity), UnitPrice: price, // #nosec G115
		AddOns: make([]OrderAddOn, 0, len(lines)), AddOnsKobo: addOnsKobo, TotalKobo: total, Currency: c.Currency,
	}
	for _, line := range lines {
		order.AddOns = append(order.AddOns, OrderAddOn{VariantID: line.VariantID, AddOnID: line.AddOnID, Name: line.name, Variant: line.variant,
			Quantity: line.Quantity, UnitPrice: Price{BaseKobo: line.UnitBase, FeeKobo: line.UnitFee, DiscountKobo: line.UnitDiscount, TotalKobo: line.UnitTotal}})
	}
	return s.placeAndPay(ctx, buyer, params, c, in.ReturnURL, in.PayWith, order, lookup)
}

func saleOpen(c ticketsdb.CheckoutContextRow, now time.Time) error {
	switch {
	case c.EventStatus != "published":
		return errEventNotFound
	case c.DateStatus != "scheduled":
		return apierr.Conflict("DATE_CANCELLED", "This date has been called off.")
	case !now.Before(c.EndsAt):
		return apierr.Conflict("DATE_OVER", "This date has already happened.")
	case c.AvailableFrom != nil && now.Before(*c.AvailableFrom):
		return apierr.Conflict("NOT_ON_SALE_YET", "These tickets aren't on sale yet.")
	case c.AvailableUntil != nil && !now.Before(*c.AvailableUntil):
		return apierr.Conflict("SALE_ENDED", "Sales for these tickets have ended.")
	}
	return nil
}

// placeAndPay places the order and, if it costs money, starts the Paystack
// payment. order arrives filled in except for what placing it decides.
func (s *Service) placeAndPay(ctx context.Context, buyer auth.Principal, params ticketsdb.PlaceOrderParams, c ticketsdb.CheckoutContextRow,
	requestedReturn string, payWith payments.Choice, order Order, lookup ticketsdb.CheckoutContextParams) (Order, error) {
	free := params.Sell
	var callback string
	var err error
	if !free {
		if !s.paystack.Configured() {
			return Order{}, errNoPayments
		}
		if callback, err = s.returnURL(requestedReturn); err != nil {
			return Order{}, err
		}
		if err := s.paystack.Check(ctx, buyer.UserID, payWith); err != nil {
			return Order{}, err
		}
		reference, err := newReference()
		if err != nil {
			return Order{}, err
		}
		params.PaymentReference, params.ExpiresAt = &reference, params.ExpiresAt.Add(holdFor)
	}

	placed, err := s.place(ctx, params, free)
	if isUnique(err, "orders_buyer_id_idempotency_key_key") {
		// Two taps raced with the same key; the other one won.
		if existing, lookupErr := s.queries.CheckoutContext(ctx, lookup); lookupErr == nil && existing.ExistingOrderID != "" {
			return s.Order(ctx, buyer, existing.ExistingOrderID)
		}
	}
	if err != nil {
		return Order{}, err
	}

	order.ID, order.CreatedAt, order.TicketIDs = placed.OrderID, placed.CreatedAt, placed.TicketIds
	if order.TicketIDs == nil {
		order.TicketIDs = []string{}
	}
	if free {
		order.PaidAt = &placed.CreatedAt
		return order, nil
	}

	started, err := s.paystack.Start(ctx, payments.Request{UserID: buyer.UserID, Choice: payWith, InitializeRequest: paystack.InitializeRequest{
		Email: c.BuyerEmail, AmountKobo: params.TotalKobo, Currency: c.Currency, Reference: *params.PaymentReference,
		CallbackURL: callback, Metadata: map[string]any{"orderId": placed.OrderID, "eventId": c.EventID},
	}})
	if err != nil {
		// Give everything back; nothing was charged.
		if _, cancelErr := s.queries.CancelOrder(ctx, ticketsdb.CancelOrderParams{ID: placed.OrderID, BuyerID: buyer.UserID}); cancelErr != nil {
			slog.ErrorContext(ctx, "releasing a checkout after a failed payment start", "order", placed.OrderID, "error", cancelErr)
		}
		return Order{}, err
	}
	if started.Settled != nil {
		return s.settled(ctx, buyer, placed.OrderID, *started.Settled)
	}
	if err := s.queries.SetPayment(ctx, ticketsdb.SetPaymentParams{ID: placed.OrderID, AuthorizationUrl: started.AuthorizationURL, AccessCode: started.AccessCode}); err != nil {
		return Order{}, err
	}
	order.Status = "pending"
	order.Payment = &Payment{Reference: *params.PaymentReference, AuthorizationURL: started.AuthorizationURL, AccessCode: started.AccessCode}
	order.ExpiresAt = &params.ExpiresAt
	return order, nil
}

// settled finishes an order whose saved card has just been charged. If
// recording it fails the money has still moved, so the order is returned
// as it stands: the webhook or the buyer's next check finishes it.
func (s *Service) settled(ctx context.Context, buyer auth.Principal, orderID string, txn paystack.Transaction) (Order, error) {
	if err := s.confirm(ctx, "verify", "charge.saved_card", txn.Reference, txn); err != nil {
		slog.ErrorContext(ctx, "confirming a saved card payment", "order", orderID, "error", err)
	}
	return s.Order(ctx, buyer, orderID)
}

// place runs the checkout statement. A plain checkout needs no transaction:
// the statement can only fully succeed or do nothing, and the tier's seat
// row is locked only while it runs. With a promo code or extras it can come
// up short on one of them after taking the rest, so it runs in a
// transaction that is rolled back in that case.
func (s *Service) place(ctx context.Context, params ticketsdb.PlaceOrderParams, free bool) (ticketsdb.PlaceOrderRow, error) {
	params.RequestID = httpx.RequestID(ctx)
	if addr, err := netip.ParseAddr(httpx.ClientIP(ctx)); err == nil {
		params.Ip = &addr
	}
	plain := params.PromoCodeID == nil && string(params.AddOns) == "[]"
	for attempt := 1; ; attempt++ {
		var err error
		if free {
			if params.Codes, err = ticketCodes(int(params.Quantity)); err != nil {
				return ticketsdb.PlaceOrderRow{}, err
			}
		}
		placed, err := s.placeOnce(ctx, params, plain)
		if codeCollision(err) && attempt < codeAttempts {
			continue
		}
		return placed, err
	}
}

func shortfall(placed ticketsdb.PlaceOrderRow) error {
	switch {
	case !placed.SeatsOk:
		return errSoldOut
	case !placed.AddOnsOk:
		return errAddOnSoldOut
	case !placed.PromoOk:
		return errPromoUsedUp
	}
	return nil
}

func (s *Service) placeOnce(ctx context.Context, params ticketsdb.PlaceOrderParams, plain bool) (ticketsdb.PlaceOrderRow, error) {
	if plain {
		placed, err := s.queries.PlaceOrder(ctx, params)
		if err != nil {
			return placed, err
		}
		return placed, shortfall(placed)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ticketsdb.PlaceOrderRow{}, err
	}
	defer tx.Rollback(ctx)
	placed, err := s.queries.WithTx(tx).PlaceOrder(ctx, params)
	if err != nil {
		return placed, err
	}
	if err := shortfall(placed); err != nil {
		return placed, err // rolled back by the deferred Rollback
	}
	return placed, tx.Commit(ctx)
}

// ---- upgrades ----

// Upgrade moves a ticket to a better tier on the same date, for the
// difference in price. The new seat is held while the buyer pays; paying
// moves the ticket and frees its old seat. Only up, never down.
func (s *Service) Upgrade(ctx context.Context, holder auth.Principal, ticketID, tierID, returnURL string, payWith payments.Choice) (Order, error) {
	t, err := s.queries.UpgradeContext(ctx, ticketsdb.UpgradeContextParams{TicketID: ticketID, HolderID: holder.UserID, TierID: tierID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, errTicketNotFound
	}
	if err != nil {
		return Order{}, err
	}
	now := s.now()
	if t.TicketStatus != "valid" {
		return Order{}, apierr.Conflict("TICKET_NOT_UPGRADABLE", "Only a ticket that hasn't been used can be upgraded.")
	}
	if t.Listed {
		return Order{}, apierr.Conflict("TICKET_LISTED", "Take the ticket off resale before upgrading it.")
	}
	if t.NewTierID == t.CurrentTierID {
		return Order{}, invalid("tierId", "That's already your ticket's tier.")
	}
	c := ticketsdb.CheckoutContextRow{
		EventID: t.EventID, EventStatus: t.EventStatus, EventName: t.EventName, FeeMode: t.FeeMode, PlatformFeeBps: t.PlatformFeeBps,
		PlatformFeeFlatKobo: t.PlatformFeeFlatKobo,
		Currency:            t.Currency, DateID: t.DateID, StartsAt: t.StartsAt, EndsAt: t.EndsAt, DateStatus: t.DateStatus,
		TierID: t.NewTierID, TierName: t.NewTierName, PriceKobo: t.NewPriceKobo, AvailableFrom: t.AvailableFrom,
		AvailableUntil: t.AvailableUntil, BuyerEmail: t.BuyerEmail,
	}
	if err := saleOpen(c, now); err != nil {
		return Order{}, err
	}
	price := priceItem(t.NewPriceKobo, ticketFee(t.PlatformFeeBps, t.PlatformFeeFlatKobo), t.FeeMode, nil)
	difference := price.TotalKobo - t.PaidKobo
	if difference <= 0 {
		return Order{}, apierr.Conflict("NOT_AN_UPGRADE", "That tier doesn't cost more than what you paid.")
	}
	params := ticketsdb.PlaceOrderParams{
		BuyerID: holder.UserID, EventID: t.EventID, DateID: t.DateID, TierID: t.NewTierID, Quantity: 1, Kind: "upgrade",
		UpgradeTicketID: &ticketID, UnitBaseKobo: price.BaseKobo, UnitFeeKobo: price.FeeKobo, UnitTotalKobo: price.TotalKobo,
		// Vera's cut of an upgrade is what its fee grows by.
		TotalKobo: difference, VeraFeeKobo: max(price.FeeKobo-t.PaidFeeKobo, 0), FeeMode: t.FeeMode, PlatformFeeBps: t.PlatformFeeBps, Currency: t.Currency,
		AddOns: []byte("[]"), ExpiresAt: now, Codes: []string{},
	}
	order := Order{
		Status: "pending", Kind: "upgrade", UpgradeTicketID: &ticketID, EventID: t.EventID, EventName: t.EventName, DateID: t.DateID,
		StartsAt: t.StartsAt, EndsAt: t.EndsAt, TierID: t.NewTierID, TierName: t.NewTierName, Quantity: 1, UnitPrice: price,
		AddOns: []OrderAddOn{}, TotalKobo: difference, Currency: t.Currency,
	}
	return s.placeAndPay(ctx, holder, params, c, returnURL, payWith, order, ticketsdb.CheckoutContextParams{})
}
