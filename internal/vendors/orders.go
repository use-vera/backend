package vendors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/vendors/vendorsdb"
)

const (
	// OrderReferencePrefix marks an order's Paystack reference, so the
	// payment webhook can hand it here.
	OrderReferencePrefix = "VRO-"
	// How long an order's stock is held while the buyer is on Paystack.
	orderHoldFor    = 15 * time.Minute
	maxOrderLines   = 20
	maxOrderUnits   = 30
	maxLineUnits    = 20
	maxUnpaidOrders = 3
	// A vendor can open this long before the date starts, to be ready.
	openAhead = 12 * time.Hour
)

var (
	errOrderNotFound   = apierr.New(404, "ORDER_NOT_FOUND", "That order doesn't exist.")
	errTicketNeeded    = apierr.New(403, "TICKET_NEEDED", "You need a ticket to this event to see its stalls.")
	errDateTicket      = apierr.New(403, "TICKET_NEEDED", "You need a ticket for today to order here.")
	errNotStarted      = apierr.Conflict("NOT_STARTED", "You can order once the event starts.")
	errStallClosed     = apierr.Conflict("STALL_CLOSED", "This stall isn't taking orders right now.")
	errEventOver       = apierr.Conflict("EVENT_OVER", "This event is over.")
	errNotConfirmed    = apierr.Conflict("STALL_NOT_CONFIRMED", "The stall has to be confirmed first.")
	errTooEarlyToOpen  = apierr.Conflict("TOO_EARLY", "You can open your stall from 12 hours before the event starts.")
	errEmptyMenu       = apierr.Conflict("EMPTY_MENU", "Add something to sell before you open.")
	errItemUnavailable = apierr.Conflict("ITEM_UNAVAILABLE", "Something in your order isn't available any more. Check the menu again.")
	errPriceChanged    = apierr.Conflict("PRICE_CHANGED", "A price changed since you opened the menu. Check your order again.")
	errTooManyUnpaid   = apierr.Conflict("FINISH_PAYING", "You have orders waiting to be paid for. Finish or cancel those first.")
	errOrderStage      = apierr.Conflict("WRONG_STAGE", "That order has moved on. Refresh to see where it is.")
	errCodeNotFound    = apierr.New(404, "CODE_NOT_FOUND", "No order at this stall has that code.")
)

// ---- The menu, for people going ----

type MenuStall struct {
	ID         string   `json:"id"`
	VendorName string   `json:"vendorName"`
	LogoURL    string   `json:"logoUrl"`
	Categories []string `json:"categories"`
	StallType  string   `json:"stallType"`
	Open       bool     `json:"open"`
	ItemCount  int32    `json:"itemCount"`
	// ItemNames are the first few, as a taste of what's there.
	ItemNames []string `json:"itemNames"`
}

// EventMenu lists an event's confirmed stalls for someone with a ticket
// (or the organiser).
func (s *Service) EventMenu(ctx context.Context, viewer auth.Principal, eventID string) ([]MenuStall, error) {
	access, err := s.queries.EventMenuAccess(ctx, vendorsdb.EventMenuAccessParams{ViewerID: viewer.UserID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errEventNotFound
	}
	if err != nil {
		return nil, err
	}
	if !access.HoldsTicket && !access.RunsIt {
		return nil, errTicketNeeded
	}
	rows, err := s.queries.EventMenu(ctx, eventID)
	if err != nil {
		return nil, err
	}
	out := make([]MenuStall, 0, len(rows))
	for _, r := range rows {
		out = append(out, MenuStall{ID: r.ID, VendorName: r.VendorName, LogoURL: r.VendorLogoUrl, Categories: r.VendorCategories,
			StallType: r.StallTypeName, Open: r.IsOpen, ItemCount: r.Items, ItemNames: r.Names})
	}
	return out, nil
}

// MenuItem is something a stall sells at this event. Offered is for the
// vendor's own desk; buyers only ever see offered items.
type MenuItem struct {
	Item
	Offered bool `json:"offered"`
	SoldOut bool `json:"soldOut"`
}

type StallMenu struct {
	StallID string     `json:"stallId"`
	Event   StallEvent `json:"event"`
	Vendor  struct {
		Name       string   `json:"name"`
		Bio        string   `json:"bio"`
		LogoURL    string   `json:"logoUrl"`
		Photos     []string `json:"photos"`
		Categories []string `json:"categories"`
		Instagram  string   `json:"instagram"`
	} `json:"vendor"`
	Items []MenuItem `json:"items"`
	// CanOrder says whether the viewer can order now; WhyNot says what's in
	// the way, in words for them.
	CanOrder bool   `json:"canOrder"`
	WhyNot   string `json:"whyNot"`
}

// selling loads a confirmed stall at a published event.
func (s *Service) selling(ctx context.Context, viewer auth.Principal, stallID string) (vendorsdb.StallSellingRow, error) {
	row, err := s.queries.StallSelling(ctx, vendorsdb.StallSellingParams{ViewerID: viewer.UserID, StallID: stallID})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, errStallNotFound
	}
	return row, err
}

// refusal is why this viewer can't order at a stall now, or nil.
func (s *Service) refusal(row vendorsdb.StallSellingRow) error {
	switch {
	case row.DateID == "":
		return errEventOver
	case !row.HoldsDate:
		return errDateTicket
	case s.now().Before(row.StartsAt):
		return errNotStarted
	case row.OpenDateID == nil || *row.OpenDateID != row.DateID:
		return errStallClosed
	}
	return nil
}

func (s *Service) menuItems(ctx context.Context, stallID string) ([]MenuItem, error) {
	rows, err := s.queries.StallMenuItems(ctx, stallID)
	if err != nil {
		return nil, err
	}
	out := make([]MenuItem, 0, len(rows))
	for _, r := range rows {
		item := MenuItem{Offered: r.Offered, SoldOut: r.SoldOut, Item: Item{ID: r.ID, Kind: r.Kind, Name: r.Name, Description: r.Description,
			PhotoURL: r.PhotoUrl, PriceKobo: r.PriceKobo, AdultOnly: r.AdultOnly, SortOrder: r.SortOrder, Variants: []Variant{}}}
		if err := json.Unmarshal(r.Variants, &item.Variants); err != nil {
			return nil, fmt.Errorf("vendors: reading variants of %s: %w", r.ID, err)
		}
		// Counted stock that has all gone is sold out, whatever the switch says.
		if !slices.ContainsFunc(item.Variants, func(v Variant) bool { return v.Stock == nil || *v.Stock > 0 }) {
			item.SoldOut = true
		}
		out = append(out, item)
	}
	return out, nil
}

// Menu is one stall's menu for someone with a ticket to its event.
func (s *Service) Menu(ctx context.Context, viewer auth.Principal, stallID string) (StallMenu, error) {
	row, err := s.selling(ctx, viewer, stallID)
	if err != nil {
		return StallMenu{}, err
	}
	if row.Status != "confirmed" || row.EventStatus != "published" {
		return StallMenu{}, errStallNotFound
	}
	if !row.HoldsTicket && viewer.UserID != row.OrganizerID && viewer.UserID != row.VendorOwnerID {
		return StallMenu{}, errTicketNeeded
	}
	items, err := s.menuItems(ctx, stallID)
	if err != nil {
		return StallMenu{}, err
	}
	out := StallMenu{StallID: row.ID, Event: StallEvent{ID: row.EventID, Name: row.EventName, StartsAt: row.StartsAt, Status: row.EventStatus}, CanOrder: true,
		Items: slices.DeleteFunc(items, func(i MenuItem) bool { return !i.Offered })}
	out.Vendor.Name, out.Vendor.Bio, out.Vendor.LogoURL, out.Vendor.Photos = row.VendorName, row.VendorBio, row.VendorLogoUrl, row.VendorPhotos
	out.Vendor.Categories, out.Vendor.Instagram = row.VendorCategories, row.VendorInstagram
	if why := s.refusal(row); why != nil {
		out.CanOrder, out.WhyNot = false, message(why)
	} else if viewer.UserID == row.VendorOwnerID {
		out.CanOrder, out.WhyNot = false, "This is your own stall."
	}
	return out, nil
}

func message(err error) string {
	var known *apierr.Error
	if errors.As(err, &known) {
		return known.Message
	}
	return ""
}

// ---- Orders ----

type OrderLine struct {
	Name      string `json:"name"`
	Variant   string `json:"variant"`
	Kind      string `json:"kind"`
	AdultOnly bool   `json:"adultOnly"`
	UnitKobo  int64  `json:"unitKobo"`
	Quantity  int32  `json:"quantity"`
}

type OrderPayment struct {
	Reference        string    `json:"reference"`
	AuthorizationURL *string   `json:"authorizationUrl"`
	ExpiresAt        time.Time `json:"expiresAt"`
}

type Order struct {
	ID         string      `json:"id"`
	StallID    string      `json:"stallId"`
	VendorName string      `json:"vendorName"`
	VendorLogo string      `json:"vendorLogoUrl"`
	EventID    string      `json:"eventId"`
	EventName  string      `json:"eventName"`
	Status     string      `json:"status"`
	Number     *int32      `json:"number"`
	Note       string      `json:"note"`
	Items      []OrderLine `json:"items"`
	ItemsKobo  int64       `json:"itemsKobo"`
	// The buyer's side only: what they paid in all, and the code they show.
	ProcessingFeeKobo *int64        `json:"processingFeeKobo,omitempty"`
	AmountKobo        *int64        `json:"amountKobo,omitempty"`
	Code              *string       `json:"code,omitempty"`
	Payment           *OrderPayment `json:"payment,omitempty"`
	// The vendor's side only.
	BuyerName    *string    `json:"buyerName,omitempty"`
	YouCan       []string   `json:"youCan"`
	RefundReason string     `json:"refundReason"`
	CreatedAt    time.Time  `json:"createdAt"`
	PaidAt       *time.Time `json:"paidAt"`
	ReadyAt      *time.Time `json:"readyAt"`
	CollectedAt  *time.Time `json:"collectedAt"`
}

// orderActions is what a vendor can do with an order at each stage.
func orderActions(card vendorsdb.StallOrderCard) []string {
	if card.SettledAt != nil {
		return []string{}
	}
	switch card.Status {
	case "paid":
		return []string{"start", "ready", "refund"}
	case "preparing":
		return []string{"ready", "refund"}
	case "ready":
		return []string{"refund"}
	}
	return []string{}
}

func presentOrder(card vendorsdb.StallOrderCard, role string) (Order, error) {
	out := Order{ID: card.ID, StallID: card.StallID, VendorName: card.VendorName, VendorLogo: card.VendorLogoUrl, EventID: card.EventID, EventName: card.EventName,
		Status: card.Status, Number: card.Number, Note: card.Note, ItemsKobo: card.ItemsKobo, RefundReason: card.RefundReason, YouCan: []string{},
		CreatedAt: card.CreatedAt, PaidAt: card.PaidAt, ReadyAt: card.ReadyAt, CollectedAt: card.CollectedAt}
	if err := json.Unmarshal(card.Items, &out.Items); err != nil {
		return out, fmt.Errorf("vendors: reading items of order %s: %w", card.ID, err)
	}
	if role == "vendor" {
		out.BuyerName, out.YouCan = &card.BuyerName, orderActions(card)
		return out, nil
	}
	out.ProcessingFeeKobo, out.AmountKobo = &card.ProcessingFeeKobo, &card.AmountKobo
	switch card.Status {
	case "paid", "preparing", "ready":
		out.Code = &card.Code
	case "pending":
		out.YouCan = []string{"pay", "cancel"}
		out.Payment = &OrderPayment{Reference: card.PaymentReference, AuthorizationURL: card.AuthorizationUrl, ExpiresAt: card.ExpiresAt}
	}
	return out, nil
}

func presentOrders(cards []vendorsdb.StallOrderCard, role string) ([]Order, error) {
	out := make([]Order, 0, len(cards))
	for _, card := range cards {
		order, err := presentOrder(card, role)
		if err != nil {
			return nil, err
		}
		out = append(out, order)
	}
	return out, nil
}

// orderFor loads an order for its buyer or its vendor; anyone else gets a 404.
func (s *Service) orderFor(ctx context.Context, caller auth.Principal, orderID string) (vendorsdb.StallOrderCard, string, error) {
	card, err := s.queries.GetStallOrder(ctx, orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return card, "", errOrderNotFound
	}
	if err != nil {
		return card, "", err
	}
	switch caller.UserID {
	case card.BuyerID:
		return card, "buyer", nil
	case card.VendorOwnerID:
		if card.PaidAt != nil {
			return card, "vendor", nil
		}
	}
	return card, "", errOrderNotFound
}

func (s *Service) GetOrder(ctx context.Context, caller auth.Principal, orderID string) (Order, error) {
	card, role, err := s.orderFor(ctx, caller, orderID)
	if err != nil {
		return Order{}, err
	}
	return presentOrder(card, role)
}

// MyOrders is what the caller has ordered, newest first, at one event or all.
func (s *Service) MyOrders(ctx context.Context, buyer auth.Principal, eventID string) ([]Order, error) {
	params := vendorsdb.MyStallOrdersParams{BuyerID: buyer.UserID}
	if eventID != "" {
		params.EventID = &eventID
	}
	cards, err := s.queries.MyStallOrders(ctx, params)
	if err != nil {
		return nil, err
	}
	return presentOrders(cards, "buyer")
}

type OrderInputLine struct {
	ItemID    string `json:"itemId"`
	VariantID string `json:"variantId"`
	Quantity  int32  `json:"quantity"`
}

type OrderInput struct {
	Items []OrderInputLine `json:"items"`
	Note  string           `json:"note"`
	// ItemsKobo is the total the buyer was shown. A different one is refused
	// rather than charged.
	ItemsKobo int64           `json:"itemsKobo"`
	ReturnURL string          `json:"returnUrl"`
	PayWith   payments.Choice `json:"payWith"`
}

// withProcessing is what a buyer pays so the vendor gets the full price:
// the items plus Paystack's charge on the whole payment, in whole naira.
func withProcessing(itemsKobo int64) int64 {
	amount := itemsKobo
	for {
		next := (itemsKobo + paystack.EstimateFee(amount) + 99) / 100 * 100
		if next <= amount {
			return amount
		}
		amount = next
	}
}

// Order starts an order: its prices come from the menu, its stock is held,
// and a Paystack payment begins. The same key returns the same order.
func (s *Service) Order(ctx context.Context, buyer auth.Principal, stallID string, in OrderInput, idempotencyKey string) (Order, error) {
	row, err := s.selling(ctx, buyer, stallID)
	if err != nil {
		return Order{}, err
	}
	if row.Status != "confirmed" || row.EventStatus != "published" {
		return Order{}, errStallNotFound
	}
	var key *string
	if idempotencyKey != "" {
		key = &idempotencyKey
	}
	who, err := s.queries.OrderingBuyer(ctx, vendorsdb.OrderingBuyerParams{BuyerID: buyer.UserID, IdempotencyKey: key})
	if err != nil {
		return Order{}, err
	}
	if who.ExistingOrderID != "" {
		return s.GetOrder(ctx, buyer, who.ExistingOrderID)
	}
	if buyer.UserID == row.VendorOwnerID {
		return Order{}, apierr.Conflict("OWN_STALL", "You can't order from your own stall.")
	}
	if why := s.refusal(row); why != nil {
		return Order{}, why
	}
	if who.Unpaid >= maxUnpaidOrders {
		return Order{}, errTooManyUnpaid
	}
	if !s.paystack.Configured() {
		return Order{}, errNoPayments
	}
	note, err := cleanText(in.Note, 0, 200, "note")
	if err != nil {
		return Order{}, err
	}
	callback, err := s.returnURL(in.ReturnURL)
	if err != nil {
		return Order{}, err
	}
	if err := s.paystack.Check(ctx, buyer.UserID, in.PayWith); err != nil {
		return Order{}, err
	}
	menu, err := s.menuItems(ctx, stallID)
	if err != nil {
		return Order{}, err
	}
	lines, itemsKobo, err := priceOrder(menu, in)
	if err != nil {
		return Order{}, err
	}
	if itemsKobo != in.ItemsKobo {
		return Order{}, errPriceChanged
	}
	code, err := randomCode(6)
	if err != nil {
		return Order{}, err
	}
	random, err := randomCode(16)
	if err != nil {
		return Order{}, err
	}
	reference := OrderReferencePrefix + random

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Order{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	created, err := queries.CreateStallOrder(ctx, vendorsdb.CreateStallOrderParams{StallID: stallID, EventID: row.EventID, DateID: row.DateID,
		OrganizerID: row.OrganizerID, VendorOwnerID: row.VendorOwnerID, BuyerID: buyer.UserID, Code: code, Note: note, ItemsKobo: itemsKobo,
		ProcessingFeeKobo: withProcessing(itemsKobo) - itemsKobo, PaymentReference: reference, IdempotencyKey: key, ExpiresAt: s.now().Add(orderHoldFor)})
	if err != nil {
		return Order{}, err
	}
	for i, line := range lines {
		line.OrderID, line.Position = created.ID, int32(i) // #nosec G115 -- at most 20 lines
		if err := queries.AddOrderItem(ctx, line); err != nil {
			return Order{}, err
		}
	}
	if enough, err := takeStock(ctx, queries, created.ID); err != nil {
		return Order{}, err
	} else if !enough {
		return Order{}, errItemUnavailable
	}
	if err := tx.Commit(ctx); err != nil {
		return Order{}, err
	}

	started, err := s.paystack.Start(ctx, payments.Request{UserID: buyer.UserID, Choice: in.PayWith, InitializeRequest: paystack.InitializeRequest{
		Email: who.Email, AmountKobo: created.AmountKobo, Currency: created.Currency, Reference: reference, CallbackURL: callback,
		Metadata: map[string]any{"stallOrderId": created.ID, "stallId": stallID, "eventId": row.EventID},
	}})
	if err != nil {
		if err := s.releaseOrder(ctx, created.ID); err != nil {
			slog.ErrorContext(ctx, "releasing a stall order", "order", created.ID, "error", err)
		}
		return Order{}, err
	}
	if started.Settled != nil {
		if err := s.ConfirmOrder(ctx, *started.Settled); err != nil {
			// The money has moved; the webhook or a check finishes it.
			slog.ErrorContext(ctx, "confirming a stall order by saved card", "order", created.ID, "error", err)
		}
		return s.GetOrder(ctx, buyer, created.ID)
	}
	if err := s.queries.SetStallOrderURL(ctx, vendorsdb.SetStallOrderURLParams{ID: created.ID, AuthorizationUrl: started.AuthorizationURL}); err != nil {
		return Order{}, err
	}
	return s.GetOrder(ctx, buyer, created.ID)
}

// priceOrder turns what was asked for into order lines at the menu's
// prices. The menu decides everything but the quantities.
func priceOrder(menu []MenuItem, in OrderInput) ([]vendorsdb.AddOrderItemParams, int64, error) {
	if len(in.Items) < 1 || len(in.Items) > maxOrderLines {
		return nil, 0, invalid("items", fmt.Sprintf("Order one to %d different things.", maxOrderLines))
	}
	lines := make([]vendorsdb.AddOrderItemParams, 0, len(in.Items))
	seen := map[string]bool{}
	var total int64
	var units int32
	for _, want := range in.Items {
		if want.Quantity < 1 || want.Quantity > maxLineUnits {
			return nil, 0, invalid("items", fmt.Sprintf("Up to %d of each thing.", maxLineUnits))
		}
		if seen[want.VariantID] {
			return nil, 0, invalid("items", "Put each thing in the order once, with how many.")
		}
		seen[want.VariantID] = true
		at := slices.IndexFunc(menu, func(i MenuItem) bool { return i.ID == want.ItemID })
		if at < 0 || !menu[at].Offered || menu[at].SoldOut {
			return nil, 0, errItemUnavailable
		}
		item := menu[at]
		option := slices.IndexFunc(item.Variants, func(v Variant) bool { return v.ID == want.VariantID })
		if option < 0 {
			return nil, 0, errItemUnavailable
		}
		variant := item.Variants[option]
		units += want.Quantity
		total += item.PriceKobo * int64(want.Quantity)
		lines = append(lines, vendorsdb.AddOrderItemParams{ItemID: item.ID, VariantID: &variant.ID, Kind: item.Kind, Name: item.Name,
			VariantName: variant.Name, AdultOnly: item.AdultOnly, UnitKobo: item.PriceKobo, Quantity: want.Quantity})
	}
	if units > maxOrderUnits {
		return nil, 0, invalid("items", fmt.Sprintf("Up to %d things in one order.", maxOrderUnits))
	}
	return lines, total, nil
}

// takeStock holds an order's counted stock, or reports there isn't enough
// (the caller rolls back whatever was taken).
func takeStock(ctx context.Context, queries *vendorsdb.Queries, orderID string) (bool, error) {
	wanted, err := queries.OrderStock(ctx, orderID)
	if err != nil {
		return false, err
	}
	for _, w := range wanted {
		taken, err := queries.TakeStock(ctx, vendorsdb.TakeStockParams{ID: w.VariantID, Quantity: w.Quantity})
		if err != nil {
			return false, err
		}
		if taken == 0 {
			return false, nil
		}
	}
	return true, nil
}

// releaseOrder drops an order nobody paid for and gives its stock back.
func (s *Service) releaseOrder(ctx context.Context, orderID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	n, err := queries.CancelPendingOrder(ctx, orderID)
	if err != nil {
		return err
	}
	if n == 0 {
		return errOrderStage
	}
	if err := queries.ReturnStock(ctx, []string{orderID}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CancelOrder drops the caller's order before it's paid. If the payment
// lands anyway, it's kept if the stock is still there, or goes back.
func (s *Service) CancelOrder(ctx context.Context, buyer auth.Principal, orderID string) (Order, error) {
	if _, role, err := s.orderFor(ctx, buyer, orderID); err != nil {
		return Order{}, err
	} else if role != "buyer" {
		return Order{}, errOrderNotFound
	}
	if err := s.releaseOrder(ctx, orderID); err != nil {
		return Order{}, err
	}
	return s.GetOrder(ctx, buyer, orderID)
}

// PayOrder pays for a pending order the way the buyer picked. A Paystack
// payment can't change how it's paid, so the order is placed again with a
// new one and the old is let go: the answer may have a different id. If the
// card is declined, what they wanted is held again, and the error's details
// carry that order's id so they can try another way.
func (s *Service) PayOrder(ctx context.Context, buyer auth.Principal, orderID string, in PayInput) (Order, error) {
	card, role, err := s.orderFor(ctx, buyer, orderID)
	if err != nil {
		return Order{}, err
	}
	if role != "buyer" {
		return Order{}, errOrderNotFound
	}
	if card.Status != "pending" {
		return Order{}, errOrderStage
	}
	// Nothing picked: carry on with the payment there is. One with no page is
	// a charge Paystack hasn't answered for, and mustn't be started again.
	if !in.PayWith.Given() || card.AuthorizationUrl == nil {
		return presentOrder(card, role)
	}
	if err := s.paystack.Check(ctx, buyer.UserID, in.PayWith); err != nil {
		return Order{}, err
	}
	if checked, err := s.VerifyOrder(ctx, buyer, orderID); err != nil || checked.Status != "pending" {
		return checked, err // it had gone through after all
	}
	lines, err := s.queries.OrderedVariants(ctx, orderID)
	if err != nil {
		return Order{}, err
	}
	again := OrderInput{Note: card.Note, ItemsKobo: card.ItemsKobo, ReturnURL: in.ReturnURL}
	for _, line := range lines {
		if line.VariantID == nil {
			return Order{}, errItemUnavailable
		}
		again.Items = append(again.Items, OrderInputLine{ItemID: line.ItemID, VariantID: *line.VariantID, Quantity: line.Quantity})
	}
	if err := s.releaseOrder(ctx, orderID); err != nil {
		return Order{}, err
	}
	chosen := again
	chosen.PayWith = in.PayWith
	placed, err := s.Order(ctx, buyer, card.StallID, chosen, "")
	var known *apierr.Error
	if err == nil || !errors.As(err, &known) {
		return placed, err
	}
	if held, heldErr := s.Order(ctx, buyer, card.StallID, again, ""); heldErr == nil {
		details := map[string]any{"orderId": held.ID}
		if amounts, ok := known.Details.(map[string]int64); ok {
			details["amountKobo"] = amounts["amountKobo"]
		}
		return Order{}, known.WithDetails(details)
	}
	return Order{}, err
}

// VerifyOrder asks Paystack about the caller's order and settles it.
func (s *Service) VerifyOrder(ctx context.Context, buyer auth.Principal, orderID string) (Order, error) {
	card, role, err := s.orderFor(ctx, buyer, orderID)
	if err != nil {
		return Order{}, err
	}
	if role != "buyer" {
		return Order{}, errOrderNotFound
	}
	if card.Status == "pending" || card.Status == "expired" || card.Status == "cancelled" {
		txn, err := s.paystack.Verify(ctx, card.PaymentReference)
		if err != nil {
			slog.ErrorContext(ctx, "verifying a stall order", "order", orderID, "error", err)
			return Order{}, apierr.New(502, "PAYMENT_CHECK_FAILED", "We couldn't check the payment just now. Try again in a moment.")
		}
		if err := s.ConfirmOrder(ctx, txn); err != nil {
			return Order{}, err
		}
	}
	return s.GetOrder(ctx, buyer, orderID)
}

// ConfirmOrder settles an order's payment from what Paystack reported
// (verify or the webhook). Paid in full, it joins the vendor's queue. One
// paid after its hold ran out is kept if the stock can be held again;
// otherwise it goes back.
func (s *Service) ConfirmOrder(ctx context.Context, txn paystack.Transaction) error {
	if txn.Status != "success" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	order, err := queries.LockStallOrderByReference(ctx, txn.Reference)
	if errors.Is(err, pgx.ErrNoRows) {
		slog.WarnContext(ctx, "a stall order payment for an unknown reference", "reference", txn.Reference)
		return nil
	}
	if err != nil {
		return err
	}
	if order.Status != "pending" && order.Status != "expired" && order.Status != "cancelled" {
		return nil // already settled
	}
	usable := txn.AmountKobo == order.AmountKobo && strings.EqualFold(txn.Currency, order.Currency)
	if usable && order.Status != "pending" {
		// Its hold ran out. A stall that has since closed won't make it, and
		// shouldn't be the one covering a refund for it.
		selling, err := queries.StallSelling(ctx, vendorsdb.StallSellingParams{ViewerID: order.BuyerID, StallID: order.StallID})
		if err != nil {
			return err
		}
		usable = selling.DateID == order.DateID && selling.OpenDateID != nil && *selling.OpenDateID == order.DateID
	}
	if usable && order.Status != "pending" {
		savepoint, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		enough, err := takeStock(ctx, s.queries.WithTx(savepoint), order.ID)
		if err != nil {
			return err
		}
		if enough {
			err = savepoint.Commit(ctx)
		} else {
			usable = false
			err = savepoint.Rollback(ctx)
		}
		if err != nil {
			return err
		}
	}
	if !usable {
		if order.Status == "pending" {
			if err := queries.ReturnStock(ctx, []string{order.ID}); err != nil {
				return err
			}
		}
		slog.WarnContext(ctx, "a stall order payment can't be used and will be refunded", "order", order.ID, "amountKobo", txn.AmountKobo)
		if _, err := queries.RefundStallOrder(ctx, vendorsdb.RefundStallOrderParams{ID: order.ID, Cause: "late", Reason: "The payment came after the order had closed.",
			ProcessorFeeKobo: txn.ProcessorFee(), FromStatuses: []string{"pending", "expired", "cancelled"}}); err != nil {
			return err
		}
		if err := s.tellBuyer(ctx, tx, order, "Your payment is on its way back", "It came after your order had closed, so we're refunding it."); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	number, err := queries.NextOrderNumber(ctx, order.StallID)
	if err != nil {
		return err
	}
	card, err := queries.GetStallOrder(ctx, order.ID)
	if err != nil {
		return err
	}
	presented, err := presentOrder(card, "vendor")
	if err != nil {
		return err
	}
	// Ready stock has nothing to prepare: it can be picked up at once.
	status := "paid"
	if !slices.ContainsFunc(presented.Items, func(l OrderLine) bool { return l.Kind != "ready_stock" }) {
		status = "ready"
	}
	paidAt := txn.PaidAt
	if paidAt.IsZero() {
		paidAt = s.now()
	}
	if err := queries.MarkStallOrderPaid(ctx, vendorsdb.MarkStallOrderPaidParams{ID: order.ID, Status: status, Number: number, PaidAt: paidAt,
		ProcessorFeeKobo: txn.ProcessorFee()}); err != nil {
		return err
	}
	if _, err := s.notifier.Send(ctx, tx, notify.Notification{
		UserID: order.VendorOwnerID, Kind: notify.KindStallOrder, EventID: order.EventID,
		Title: fmt.Sprintf("New order #%d", number), Body: describe(presented.Items),
		Data: map[string]string{"orderId": order.ID, "stallId": order.StallID, "eventId": order.EventID},
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// describe is an order in a line: "2 × Beef suya (Large), 1 × Zobo".
func describe(items []OrderLine) string {
	parts := make([]string, 0, len(items))
	for _, i := range items {
		part := fmt.Sprintf("%d × %s", i.Quantity, i.Name)
		if i.Variant != "Standard" {
			part += " (" + i.Variant + ")"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

func (s *Service) tellBuyer(ctx context.Context, tx pgx.Tx, order vendorsdb.StallOrder, title, body string) error {
	_, err := s.notifier.Send(ctx, tx, notify.Notification{UserID: order.BuyerID, Kind: notify.KindStallOrderUpdate, EventID: order.EventID,
		Title: title, Body: body, Data: map[string]string{"orderId": order.ID, "stallId": order.StallID, "eventId": order.EventID}})
	return err
}

// ---- The vendor's side on the day ----

type StallDesk struct {
	StallID string     `json:"stallId"`
	Event   StallEvent `json:"event"`
	EndsAt  time.Time  `json:"endsAt"`
	Open    bool       `json:"open"`
	// Started: people can order once it has and the stall is open.
	Started bool `json:"started"`
	// CanOpen is whether the switch works now; WhyNot says what's in the way.
	CanOpen    bool       `json:"canOpen"`
	WhyNot     string     `json:"whyNot"`
	Items      []MenuItem `json:"items"`
	Orders     int32      `json:"orders"`
	SalesKobo  int64      `json:"salesKobo"`
	VendorName string     `json:"vendorName"`
}

// ownStall loads a confirmed stall for the vendor who holds it.
func (s *Service) ownStall(ctx context.Context, owner auth.Principal, stallID string) (vendorsdb.StallSellingRow, error) {
	row, err := s.selling(ctx, owner, stallID)
	if err != nil {
		return row, err
	}
	if row.VendorOwnerID != owner.UserID {
		return row, errStallNotFound
	}
	if row.Status != "confirmed" {
		return row, errNotConfirmed
	}
	return row, nil
}

func (s *Service) cantOpen(row vendorsdb.StallSellingRow, items []MenuItem) error {
	switch {
	case row.DateID == "" || row.EventStatus != "published":
		return errEventOver
	case s.now().Before(row.StartsAt.Add(-openAhead)):
		return errTooEarlyToOpen
	case !slices.ContainsFunc(items, func(i MenuItem) bool { return i.Offered }):
		return errEmptyMenu
	}
	return nil
}

// Desk is a vendor's stall on the day: whether it's open, what's on the
// menu, and what it has sold.
func (s *Service) Desk(ctx context.Context, owner auth.Principal, stallID string) (StallDesk, error) {
	row, err := s.ownStall(ctx, owner, stallID)
	if err != nil {
		return StallDesk{}, err
	}
	items, err := s.menuItems(ctx, stallID)
	if err != nil {
		return StallDesk{}, err
	}
	out := StallDesk{StallID: row.ID, VendorName: row.VendorName, EndsAt: row.EndsAt, Items: items, CanOpen: true, Started: !s.now().Before(row.StartsAt),
		Event: StallEvent{ID: row.EventID, Name: row.EventName, StartsAt: row.StartsAt, Status: row.EventStatus},
		Open:  row.DateID != "" && row.OpenDateID != nil && *row.OpenDateID == row.DateID}
	if why := s.cantOpen(row, items); why != nil {
		out.CanOpen, out.WhyNot = false, message(why)
	}
	if row.DateID != "" {
		takings, err := s.queries.StallTakings(ctx, vendorsdb.StallTakingsParams{StallID: stallID, DateID: row.DateID})
		if err != nil {
			return StallDesk{}, err
		}
		out.Orders, out.SalesKobo = takings.Orders, takings.ItemsKobo
	}
	return out, nil
}

// SetOpen opens a stall for its event's current date, or closes it. Orders
// already paid for stay in the queue either way.
func (s *Service) SetOpen(ctx context.Context, owner auth.Principal, stallID string, open bool) (StallDesk, error) {
	row, err := s.ownStall(ctx, owner, stallID)
	if err != nil {
		return StallDesk{}, err
	}
	params := vendorsdb.SetStallOpenParams{ID: stallID}
	if open {
		items, err := s.menuItems(ctx, stallID)
		if err != nil {
			return StallDesk{}, err
		}
		if why := s.cantOpen(row, items); why != nil {
			return StallDesk{}, why
		}
		params.DateID = &row.DateID
	}
	if err := s.queries.SetStallOpen(ctx, params); err != nil {
		return StallDesk{}, err
	}
	return s.Desk(ctx, owner, stallID)
}

type MenuChange struct {
	Offered bool `json:"offered"`
	SoldOut bool `json:"soldOut"`
}

// ChangeMenu says whether an item is sold at this event, and whether it
// has run out.
func (s *Service) ChangeMenu(ctx context.Context, owner auth.Principal, stallID, itemID string, in MenuChange) (StallDesk, error) {
	if _, err := s.ownStall(ctx, owner, stallID); err != nil {
		return StallDesk{}, err
	}
	n, err := s.queries.ChangeStallMenu(ctx, vendorsdb.ChangeStallMenuParams{StallID: stallID, ItemID: itemID, Offered: in.Offered, SoldOut: in.SoldOut})
	if err != nil {
		return StallDesk{}, err
	}
	if n == 0 {
		return StallDesk{}, errItemNotFound
	}
	return s.Desk(ctx, owner, stallID)
}

// StallOrders is a stall's queue, or (done) what has left it.
func (s *Service) StallOrders(ctx context.Context, owner auth.Principal, stallID string, done bool) ([]Order, error) {
	if _, err := s.ownStall(ctx, owner, stallID); err != nil {
		return nil, err
	}
	list := s.queries.StallQueue
	if done {
		list = s.queries.StallOrdersDone
	}
	cards, err := list(ctx, stallID)
	if err != nil {
		return nil, err
	}
	return presentOrders(cards, "vendor")
}

// MoveOrder starts an order, calls it ready, or refunds it because it
// can't be fulfilled.
func (s *Service) MoveOrder(ctx context.Context, owner auth.Principal, orderID, action, reason string) (Order, error) {
	_, role, err := s.orderFor(ctx, owner, orderID)
	if err != nil {
		return Order{}, err
	}
	if role != "vendor" {
		return Order{}, errOrderNotFound
	}
	reason, err = cleanText(reason, 0, 300, "reason")
	if err != nil {
		return Order{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Order{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	order, err := queries.LockStallOrder(ctx, orderID)
	if err != nil {
		return Order{}, err
	}
	card, err := queries.GetStallOrder(ctx, orderID)
	if err != nil {
		return Order{}, err
	}
	if !slices.Contains(orderActions(card), action) {
		return Order{}, errOrderStage
	}
	var moved int64
	switch action {
	case "start":
		moved, err = queries.MoveStallOrder(ctx, vendorsdb.MoveStallOrderParams{ID: orderID, Status: "preparing", FromStatuses: []string{"paid"}})
	case "ready":
		moved, err = queries.MoveStallOrder(ctx, vendorsdb.MoveStallOrderParams{ID: orderID, Status: "ready", FromStatuses: []string{"paid", "preparing"}})
		if err == nil {
			title, body := fmt.Sprintf("Order #%d is ready", deref(card.Number)), "Collect it at "+card.VendorName+" and show your code."
			if onlyServices(card) {
				title, body = "It's your turn at "+card.VendorName, "Go to the stall and show your code."
			}
			err = s.tellBuyer(ctx, tx, order, title, body)
		}
	case "refund":
		moved, err = s.refundOrder(ctx, tx, order, card.VendorName, "vendor", reason)
	}
	if err != nil {
		return Order{}, err
	}
	if moved == 0 {
		return Order{}, errOrderStage
	}
	if err := tx.Commit(ctx); err != nil {
		return Order{}, err
	}
	return s.GetOrder(ctx, owner, orderID)
}

func onlyServices(card vendorsdb.StallOrderCard) bool {
	var items []OrderLine
	if err := json.Unmarshal(card.Items, &items); err != nil {
		return false
	}
	return !slices.ContainsFunc(items, func(l OrderLine) bool { return l.Kind != "service" })
}

func deref(n *int32) int32 {
	if n == nil {
		return 0
	}
	return *n
}

// refundOrder queues an order's whole payment to go back, and tells the buyer.
func (s *Service) refundOrder(ctx context.Context, tx pgx.Tx, order vendorsdb.StallOrder, vendorName, cause, reason string) (int64, error) {
	n, err := s.queries.WithTx(tx).RefundStallOrder(ctx, vendorsdb.RefundStallOrderParams{ID: order.ID, Cause: cause, Reason: reason,
		FromStatuses: []string{"paid", "preparing", "ready"}})
	if err != nil || n == 0 {
		return n, err
	}
	body := fmt.Sprintf("%s is on its way back to you.", naira(order.AmountKobo))
	if reason != "" {
		body = strings.TrimRight(reason, ".") + ". " + body
	}
	return n, s.tellBuyer(ctx, tx, order, fmt.Sprintf("Order #%d at %s was refunded", deref(order.Number), vendorName), body)
}

// Collect hands an order over: the vendor scans or types the buyer's code.
// An order can be handed over before it was marked ready.
func (s *Service) Collect(ctx context.Context, owner auth.Principal, stallID, code string) (Order, error) {
	if _, err := s.ownStall(ctx, owner, stallID); err != nil {
		return Order{}, err
	}
	orderID, err := s.queries.StallOrderByCode(ctx, vendorsdb.StallOrderByCodeParams{StallID: stallID, Code: cleanCode(code)})
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, errCodeNotFound
	}
	if err != nil {
		return Order{}, err
	}
	moved, err := s.queries.MoveStallOrder(ctx, vendorsdb.MoveStallOrderParams{ID: orderID, Status: "collected", FromStatuses: []string{"paid", "preparing", "ready"}})
	if err != nil {
		return Order{}, err
	}
	order, err := s.GetOrder(ctx, owner, orderID)
	if err != nil {
		return Order{}, err
	}
	if moved == 0 {
		if order.Status == "collected" {
			return Order{}, apierr.Conflict("ALREADY_COLLECTED", fmt.Sprintf("Order #%d has already been handed over.", deref(order.Number)))
		}
		return Order{}, apierr.Conflict("ORDER_REFUNDED", fmt.Sprintf("Order #%d was refunded, so there's nothing to hand over.", deref(order.Number)))
	}
	return order, nil
}

// cleanCode reads a code as people type it: any case, O for 0, I or L for 1.
func cleanCode(raw string) string {
	return strings.NewReplacer(" ", "", "-", "", "O", "0", "I", "1", "L", "1").Replace(strings.ToUpper(strings.TrimSpace(raw)))
}

// ---- Background jobs ----

// ExpireOrders gives back stock held by orders nobody paid for in time.
func (s *Service) ExpireOrders(ctx context.Context) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	ids, err := queries.ExpireStallOrders(ctx)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := queries.ReturnStock(ctx, ids); err != nil {
		return 0, err
	}
	return len(ids), tx.Commit(ctx)
}

// CloseUnserved refunds paid orders that won't be served: the event or date
// was called off, or it ended and the stall never got them ready.
func (s *Service) CloseUnserved(ctx context.Context) (int, error) {
	rows, err := s.queries.UnservedOrders(ctx)
	if err != nil {
		return 0, err
	}
	closed := 0
	for _, row := range rows {
		done, err := s.closeUnserved(ctx, row.ID, row.CalledOff)
		if err != nil {
			return closed, err
		}
		if done {
			closed++
		}
	}
	return closed, nil
}

func (s *Service) closeUnserved(ctx context.Context, orderID string, calledOff bool) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	order, err := queries.LockStallOrder(ctx, orderID)
	if err != nil {
		return false, err
	}
	if !calledOff && order.Status == "ready" {
		return false, nil // got ready while we looked
	}
	card, err := queries.GetStallOrder(ctx, orderID)
	if err != nil {
		return false, err
	}
	cause, reason := "vendor", "The event ended before your order was ready."
	if calledOff {
		cause, reason = "organizer", "The event was called off."
	}
	n, err := s.refundOrder(ctx, tx, order, card.VendorName, cause, reason)
	if err != nil || n == 0 {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// SendOrderRefunds sends refunded orders' money back through Paystack.
func (s *Service) SendOrderRefunds(ctx context.Context) (int, error) {
	due, err := s.queries.StallOrderRefundsDue(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, r := range due {
		if err := s.paystack.Refund(ctx, paystack.RefundRequest{Transaction: r.PaymentReference, AmountKobo: r.AmountKobo, Currency: r.Currency}); err != nil {
			slog.ErrorContext(ctx, "stall order refund not accepted by Paystack", "order", r.ID, "error", err)
			continue
		}
		if err := s.queries.StallOrderRefunded(ctx, r.ID); err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}

// SettleOrders makes vendors' sales withdrawable once their date has been
// over for the settling delay, like ticket money.
func (s *Service) SettleOrders(delay time.Duration) func(context.Context) (int, error) {
	return func(ctx context.Context) (int, error) {
		settled, err := s.queries.SettleStallOrders(ctx, delay)
		if err != nil {
			return 0, err
		}
		if settled.Orders > 0 {
			slog.InfoContext(ctx, "settled stall sales", "orders", settled.Orders, "amountKobo", settled.AmountKobo)
		}
		return int(settled.Orders), nil
	}
}
