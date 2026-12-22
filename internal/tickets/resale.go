package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/use-vera/backend/internal/notify"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

// Resale: a ticket holder lists their ticket at a price up to the event's
// cap above what it cost; buyers pay that price plus Vera's fee (5% + ₦100)
// and the seller receives their whole asking price. Buyers can also make
// an offer, lower or higher, up to the same cap; a seller who accepts sets the ticket aside for that bidder for the
// event's bid window. The seller's money waits in their wallet until the
// date is over, like an organizer's.

var (
	errListingNotFound = apierr.NotFound("That ticket isn't for sale any more.")
	errResaleOff       = apierr.Conflict("RESALE_OFF", "The organizer doesn't allow resale for this event.")
)

type Bid struct {
	ID         string    `json:"id"`
	AmountKobo int64     `json:"amountKobo"`
	Status     string    `json:"status"`
	CreatedAt  time.Time `json:"createdAt"`
	Bidder     Bidder    `json:"bidder"`
}

// Bidder is who made an offer, shown to the seller alone.
type Bidder struct {
	ID        string  `json:"id"`
	FullName  string  `json:"fullName"`
	Handle    *string `json:"handle"`
	AvatarURL string  `json:"avatarUrl"`
}

type Listing struct {
	ID string `json:"id"`
	// PriceKobo is what the seller receives; BuyerPays adds Vera's fee.
	PriceKobo     int64      `json:"priceKobo"`
	FeeKobo       int64      `json:"feeKobo"`
	BuyerPaysKobo int64      `json:"buyerPaysKobo"`
	ReservedUntil *time.Time `json:"reservedUntil"`
	BeingPaidFor  bool       `json:"beingPaidFor"`
	ListedAt      time.Time  `json:"listedAt"`
	Bids          []Bid      `json:"bids"`
}

type ResaleOptions struct {
	CanList bool `json:"canList"`
	// Reason says why not, when CanList is false.
	Reason       string `json:"reason,omitempty"`
	MaxPriceKobo int64  `json:"maxPriceKobo"`
	AllowsBids   bool   `json:"allowsBids"`
	Currency     string `json:"currency"`
	// FeeBps and FeeFlatKobo are Vera's fee, which buyers pay on top.
	FeeBps      int32 `json:"feeBps"`
	FeeFlatKobo int64 `json:"feeFlatKobo"`
	// BidWindowHours is how long a buyer has to pay for an accepted offer.
	BidWindowHours int32    `json:"bidWindowHours"`
	Listing        *Listing `json:"listing"`
}

func resaleFee(priceKobo int64, bps int32, flat int64) int64 {
	return priceItem(priceKobo, ticketFee(bps, flat), "passed_on", nil).FeeKobo
}

// notHolding is the answer for a ticket that isn't this person's: that it was
// sold, with the sale, when it's one they listed; otherwise not found.
func (s *Service) notHolding(ctx context.Context, who auth.Principal, ticketID string) error {
	sale, err := s.queries.SoldResale(ctx, ticketsdb.SoldResaleParams{TicketID: ticketID, SellerID: who.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errTicketNotFound
	}
	if err != nil {
		return err
	}
	return apierr.New(http.StatusNotFound, "TICKET_SOLD", "Your ticket has been sold.").WithDetails(map[string]any{
		"eventId": sale.EventID, "eventName": sale.EventName, "buyerName": sale.BuyerName, "amountKobo": sale.AmountKobo, "soldAt": sale.PaidAt,
	})
}

// ResaleOptions is a ticket's resale state for its holder. One query.
func (s *Service) ResaleOptions(ctx context.Context, holder auth.Principal, ticketID string) (ResaleOptions, error) {
	row, err := s.queries.ResaleOptions(ctx, ticketsdb.ResaleOptionsParams{TicketID: ticketID, HolderID: holder.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ResaleOptions{}, s.notHolding(ctx, holder, ticketID)
	}
	if err != nil {
		return ResaleOptions{}, err
	}
	options := ResaleOptions{
		MaxPriceKobo: row.FaceKobo * int64(100+row.ResaleMaxMarkupPct) / 100,
		AllowsBids:   row.ResaleAllowBids, Currency: row.Currency,
		FeeBps: row.PlatformFeeBps, FeeFlatKobo: row.PlatformFeeFlatKobo, BidWindowHours: int32(row.ResaleBidWindowHours),
	}
	switch {
	case !row.ResaleEnabled:
		options.Reason = "The organizer doesn't allow resale for this event."
	case row.TicketStatus != "valid":
		options.Reason = "Only an unused ticket can be resold."
	case row.DateStatus != "scheduled" || !row.EndsAt.After(s.now()):
		options.Reason = "This date is over or called off."
	case row.FaceKobo <= 0:
		options.Reason = "Free tickets can be sent to someone, not sold."
	case row.BeingSent:
		options.Reason = "You've offered this ticket to someone. Withdraw the offer first."
	default:
		options.CanList = true
	}
	if row.ListingID != nil {
		listing := &Listing{
			ID: *row.ListingID, PriceKobo: *row.ListingPriceKobo, ListedAt: *row.ListedAt, Bids: []Bid{},
			BeingPaidFor: row.HeldUntil != nil && row.HeldUntil.After(s.now()),
		}
		if row.ReservedUntil != nil && row.ReservedUntil.After(s.now()) {
			listing.ReservedUntil = row.ReservedUntil
		}
		listing.FeeKobo = resaleFee(listing.PriceKobo, row.PlatformFeeBps, row.PlatformFeeFlatKobo)
		listing.BuyerPaysKobo = listing.PriceKobo + listing.FeeKobo
		if err := json.Unmarshal(row.Bids, &listing.Bids); err != nil {
			return ResaleOptions{}, fmt.Errorf("tickets: reading bids: %w", err)
		}
		options.Listing = listing
	}
	return options, nil
}

// ListForResale puts a ticket up for sale (or changes its price).
func (s *Service) ListForResale(ctx context.Context, seller auth.Principal, ticketID string, priceKobo int64) (ResaleOptions, error) {
	options, err := s.ResaleOptions(ctx, seller, ticketID)
	if err != nil {
		return ResaleOptions{}, err
	}
	if !options.CanList {
		return ResaleOptions{}, apierr.Conflict("NOT_RESELLABLE", options.Reason)
	}
	if priceKobo <= 0 || priceKobo%100 != 0 {
		return ResaleOptions{}, invalid("priceKobo", "Set a price in whole naira.")
	}
	if priceKobo > options.MaxPriceKobo {
		return ResaleOptions{}, apierr.BadRequest("VALIDATION_FAILED", fmt.Sprintf("The organizer allows up to %s for this ticket.", mail.Naira(options.MaxPriceKobo))).
			WithDetails(map[string]string{"field": "priceKobo", "maxPriceKobo": fmt.Sprint(options.MaxPriceKobo)})
	}
	row, err := s.queries.ListForResale(ctx, ticketsdb.ListForResaleParams{TicketID: ticketID, SellerID: seller.UserID, PriceKobo: priceKobo})
	if err != nil {
		return ResaleOptions{}, err
	}
	if row == "" {
		return ResaleOptions{}, apierr.Conflict("LISTING_BUSY", "Someone is paying for this ticket, or you've accepted an offer. Try again once that's done.")
	}
	return s.ResaleOptions(ctx, seller, ticketID)
}

// TakeDown takes a ticket off sale, unless someone is paying for it.
func (s *Service) TakeDown(ctx context.Context, seller auth.Principal, ticketID string) error {
	n, err := s.queries.TakeDownListing(ctx, ticketsdb.TakeDownListingParams{TicketID: ticketID, SellerID: seller.UserID})
	if err != nil {
		return err
	}
	if n == 0 {
		if _, err := s.ResaleOptions(ctx, seller, ticketID); err != nil {
			return err
		}
		return apierr.Conflict("LISTING_BUSY", "It isn't for sale, or someone is paying for it right now.")
	}
	return nil
}

type MarketListing struct {
	ID            string    `json:"id"`
	DateID        string    `json:"dateId"`
	StartsAt      time.Time `json:"startsAt"`
	EndsAt        time.Time `json:"endsAt"`
	TierName      string    `json:"tierName"`
	PriceKobo     int64     `json:"priceKobo"`
	FeeKobo       int64     `json:"feeKobo"`
	BuyerPaysKobo int64     `json:"buyerPaysKobo"`
	Currency      string    `json:"currency"`
	AllowsBids    bool      `json:"allowsBids"`
	// MaxPriceKobo is the most it can be resold for, so the most to offer.
	MaxPriceKobo int64 `json:"maxPriceKobo"`
	// FeeBps and FeeFlatKobo are Vera's fee on an offer, for showing its total
	// before it's made. What's charged is worked out here again.
	FeeBps      int32     `json:"feeBps"`
	FeeFlatKobo int64     `json:"feeFlatKobo"`
	Mine        bool      `json:"mine"`
	ListedAt    time.Time `json:"listedAt"`
	// MyBid is the viewer's latest offer on it; when accepted, the listing is
	// set aside for them until ReservedUntil.
	MyBid         *MarketBid `json:"myBid"`
	ReservedUntil *time.Time `json:"reservedUntil"`
}

type MarketBid struct {
	AmountKobo int64 `json:"amountKobo"`
	// BuyerPaysKobo is the offer plus Vera's fee: what's charged if accepted.
	BuyerPaysKobo int64  `json:"buyerPaysKobo"`
	Status        string `json:"status"`
}

// Market lists an event's tickets for sale, cheapest first. One query.
func (s *Service) Market(ctx context.Context, viewer *auth.Principal, eventID, dateID string) ([]MarketListing, error) {
	params := ticketsdb.ResaleMarketParams{EventID: eventID}
	if viewer != nil {
		params.ViewerID = &viewer.UserID
	}
	if dateID != "" {
		params.DateID = &dateID
	}
	rows, err := s.queries.ResaleMarket(ctx, params)
	if err != nil {
		return nil, err
	}
	out := make([]MarketListing, 0, len(rows))
	for _, row := range rows {
		fee := resaleFee(row.PriceKobo, row.PlatformFeeBps, row.PlatformFeeFlatKobo)
		listing := MarketListing{
			ID: row.ID, DateID: row.DateID, StartsAt: row.StartsAt, EndsAt: row.EndsAt, TierName: row.TierName,
			PriceKobo: row.PriceKobo, FeeKobo: fee, BuyerPaysKobo: row.PriceKobo + fee, Currency: row.Currency,
			AllowsBids: row.ResaleAllowBids, Mine: row.Mine, ListedAt: row.CreatedAt,
			MaxPriceKobo: row.MaxPriceKobo, FeeBps: row.PlatformFeeBps, FeeFlatKobo: row.PlatformFeeFlatKobo,
		}
		if row.MyBidStatus != "" {
			listing.MyBid = &MarketBid{AmountKobo: row.MyBidKobo, Status: row.MyBidStatus,
				BuyerPaysKobo: row.MyBidKobo + resaleFee(row.MyBidKobo, row.PlatformFeeBps, row.PlatformFeeFlatKobo)}
			if row.MyBidStatus == "accepted" {
				listing.ReservedUntil = row.ReservedUntil
			}
		}
		out = append(out, listing)
	}
	return out, nil
}

// AcceptedOffer is a resale ticket set aside for the viewer: the seller took
// their offer, and it's theirs once they pay before ReservedUntil.
type AcceptedOffer struct {
	ListingID     string    `json:"listingId"`
	EventID       string    `json:"eventId"`
	EventName     string    `json:"eventName"`
	ImageURL      string    `json:"imageUrl"`
	StartsAt      time.Time `json:"startsAt"`
	Timezone      string    `json:"timezone"`
	TierName      string    `json:"tierName"`
	AmountKobo    int64     `json:"amountKobo"`
	BuyerPaysKobo int64     `json:"buyerPaysKobo"`
	Currency      string    `json:"currency"`
	ReservedUntil time.Time `json:"reservedUntil"`
	// Paying: they've started a payment that isn't confirmed yet.
	Paying bool `json:"paying"`
}

// AcceptedOffers lists what the viewer can pay for now, soonest to run out first.
func (s *Service) AcceptedOffers(ctx context.Context, viewer auth.Principal) ([]AcceptedOffer, error) {
	rows, err := s.queries.MyAcceptedOffers(ctx, viewer.UserID)
	if err != nil {
		return nil, err
	}
	out := make([]AcceptedOffer, 0, len(rows))
	for _, row := range rows {
		out = append(out, AcceptedOffer{
			ListingID: row.ListingID, EventID: row.EventID, EventName: row.EventName, ImageURL: row.ImageUrl,
			StartsAt: row.StartsAt, Timezone: row.Timezone, TierName: row.TierName, AmountKobo: row.AmountKobo,
			BuyerPaysKobo: row.AmountKobo + resaleFee(row.AmountKobo, row.PlatformFeeBps, row.PlatformFeeFlatKobo),
			Currency:      row.Currency, ReservedUntil: *row.ReservedUntil, Paying: row.Paying,
		})
	}
	return out, nil
}

// Bid makes an offer, up to the most the ticket can be resold for, and tells
// the seller.
func (s *Service) Bid(ctx context.Context, bidder auth.Principal, listingID string, amountKobo int64) (string, error) {
	if amountKobo <= 0 || amountKobo%100 != 0 {
		return "", invalid("amountKobo", "Offer an amount in whole naira.")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).PlaceBid(ctx, ticketsdb.PlaceBidParams{ListingID: listingID, BidderID: bidder.UserID, AmountKobo: amountKobo})
	if err != nil {
		return "", err
	}
	switch {
	case !row.ListingOk:
		return "", apierr.Conflict("BID_NOT_ALLOWED", "This ticket isn't taking offers from you: it may be sold, or yours.")
	case amountKobo > row.MaxPriceKobo:
		return "", apierr.Conflict("BID_TOO_HIGH", fmt.Sprintf("The most this ticket can be resold for is %s.", mail.Naira(row.MaxPriceKobo))).
			WithDetails(map[string]any{"field": "amountKobo", "maxPriceKobo": row.MaxPriceKobo})
	case row.BidID == "":
		return "", apierr.Conflict("BID_ACCEPTED", "Your offer was already accepted. Pay for the ticket, or withdraw.")
	}
	if err := s.notify(ctx, tx, notify.Notification{
		UserID: row.SellerID, ActorID: bidder.UserID, EventID: row.EventID, Kind: notify.KindResaleBid,
		Title: row.EventName, Body: row.BidderName + " offered " + mail.Naira(amountKobo) + " for your ticket.",
		Data: map[string]string{"ticketId": row.TicketID},
		// Sending the same offer again isn't news; a new amount is.
		DedupeKey: fmt.Sprintf("resale_bid:%s:%d", row.BidID, amountKobo),
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return row.BidID, nil
}

func (s *Service) WithdrawBid(ctx context.Context, bidder auth.Principal, listingID string) error {
	n, err := s.queries.WithdrawBid(ctx, ticketsdb.WithdrawBidParams{ListingID: listingID, BidderID: bidder.UserID})
	if err != nil {
		return err
	}
	if n == 0 {
		return apierr.NotFound("You don't have an open offer on this ticket.")
	}
	return nil
}

// AcceptBid sets the ticket aside for a bidder, at their price, and emails
// them to pay before the window closes.
func (s *Service) AcceptBid(ctx context.Context, seller auth.Principal, listingID, bidID string) (time.Time, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).AcceptBid(ctx, ticketsdb.AcceptBidParams{ListingID: listingID, SellerID: seller.UserID, BidID: bidID})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, apierr.Conflict("BID_NOT_ACCEPTABLE",
			"That offer can't be accepted: it may be gone, someone may be paying, or another accepted offer is still waiting.")
	}
	if err != nil {
		return time.Time{}, err
	}
	reservedUntil := *row.ReservedUntil
	until := reservedUntil.In(lagosTime).Format("Mon 2 Jan, 3:04pm")
	if s.emails != nil {
		if err := s.emails.EnqueueEmail(ctx, tx, mail.BidAccepted(row.BidderEmail, row.EventName, mail.Naira(row.AmountKobo), until)); err != nil {
			return time.Time{}, err
		}
	}
	if err := s.notify(ctx, tx, notify.Notification{
		UserID: row.BidderID, ActorID: seller.UserID, EventID: row.EventID, Kind: notify.KindResaleBidAccepted,
		Title: row.EventName, Body: "Your offer of " + mail.Naira(row.AmountKobo) + " was accepted. Pay by " + until + " to get the ticket.",
		Data: map[string]string{"listingId": listingID},
	}); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, err
	}
	return reservedUntil, nil
}

func (s *Service) RejectBid(ctx context.Context, seller auth.Principal, listingID, bidID string) error {
	n, err := s.queries.RejectBid(ctx, ticketsdb.RejectBidParams{ListingID: listingID, SellerID: seller.UserID, BidID: bidID})
	if err != nil {
		return err
	}
	if n == 0 {
		return apierr.NotFound("That offer isn't open any more.")
	}
	return nil
}

// BuyResale starts paying for a listed ticket. The listing is held for
// this checkout while the buyer pays; the ticket moves to them when the
// payment is confirmed (verify or webhook, as for any order).
func (s *Service) BuyResale(ctx context.Context, buyer auth.Principal, listingID, requestedReturn, idempotencyKey string, payWith payments.Choice) (Order, error) {
	var key *string
	if idempotencyKey != "" {
		key = &idempotencyKey
	}
	c, err := s.queries.ResaleCheckoutContext(ctx, ticketsdb.ResaleCheckoutContextParams{ListingID: listingID, BuyerID: buyer.UserID, IdempotencyKey: key})
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, errListingNotFound
	}
	if err != nil {
		return Order{}, err
	}
	if c.ExistingOrderID != "" {
		return s.Order(ctx, buyer, c.ExistingOrderID)
	}
	now := s.now()
	switch {
	case c.ListingStatus != "listed" || c.EventStatus != "published" || c.DateStatus != "scheduled" || !c.EndsAt.After(now):
		return Order{}, errListingNotFound
	case !c.ResaleEnabled:
		return Order{}, errResaleOff
	case c.SellerID == buyer.UserID:
		return Order{}, apierr.Conflict("OWN_LISTING", "That's your own ticket.")
	case c.ReservedFor != nil && *c.ReservedFor != buyer.UserID:
		return Order{}, apierr.Conflict("RESALE_RESERVED", "The seller accepted someone's offer for this ticket. It may come back on sale.")
	case c.HeldUntil != nil && c.HeldUntil.After(now):
		return Order{}, apierr.Conflict("RESALE_HELD", "Someone is paying for this ticket right now. Try again in a few minutes.")
	}
	if !s.paystack.Configured() {
		return Order{}, errNoPayments
	}
	callback, err := s.returnURL(requestedReturn)
	if err != nil {
		return Order{}, err
	}
	price := c.PriceKobo
	if c.ReservedFor != nil && c.ReservedAmountKobo != nil {
		price = *c.ReservedAmountKobo
	}
	fee := resaleFee(price, c.PlatformFeeBps, c.PlatformFeeFlatKobo)
	if err := s.paystack.Check(ctx, buyer.UserID, payWith); err != nil {
		return Order{}, err
	}
	reference, err := newReference()
	if err != nil {
		return Order{}, err
	}
	orderID, err := secure.NewUUID()
	if err != nil {
		return Order{}, err
	}
	expires := now.Add(holdFor)
	placed, err := s.queries.PlaceResaleOrder(ctx, ticketsdb.PlaceResaleOrderParams{
		OrderID: orderID, ListingID: listingID, BuyerID: buyer.UserID, PriceKobo: price, FeeKobo: fee,
		PlatformFeeBps: c.PlatformFeeBps, Currency: c.Currency, PaymentReference: reference, IdempotencyKey: key, ExpiresAt: expires,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, apierr.Conflict("RESALE_HELD", "Someone else got to this ticket first.")
	}
	if isUnique(err, "orders_buyer_id_idempotency_key_key") {
		if again, lookupErr := s.queries.ResaleCheckoutContext(ctx, ticketsdb.ResaleCheckoutContextParams{ListingID: listingID, BuyerID: buyer.UserID, IdempotencyKey: key}); lookupErr == nil && again.ExistingOrderID != "" {
			return s.Order(ctx, buyer, again.ExistingOrderID)
		}
	}
	if err != nil {
		return Order{}, err
	}

	started, err := s.paystack.Start(ctx, payments.Request{UserID: buyer.UserID, Choice: payWith, InitializeRequest: paystack.InitializeRequest{
		Email: c.BuyerEmail, AmountKobo: price + fee, Currency: c.Currency, Reference: reference,
		CallbackURL: callback, Metadata: map[string]any{"orderId": placed.ID, "eventId": c.EventID, "listingId": listingID},
	}})
	if err != nil {
		if _, cancelErr := s.queries.CancelOrder(ctx, ticketsdb.CancelOrderParams{ID: placed.ID, BuyerID: buyer.UserID}); cancelErr != nil {
			slog.ErrorContext(ctx, "releasing a resale checkout after a failed payment start", "order", placed.ID, "error", cancelErr)
		}
		return Order{}, err
	}
	if err := s.queries.SetPayment(ctx, ticketsdb.SetPaymentParams{ID: placed.ID, AuthorizationUrl: started.AuthorizationURL, AccessCode: started.AccessCode}); err != nil {
		return Order{}, err
	}
	if err := audit.Record(ctx, s.pool, audit.Event{ActorID: buyer.UserID, Action: "resale.checkout", SubjectType: "listing", SubjectID: listingID,
		Metadata: map[string]any{"orderId": placed.ID, "priceKobo": price}}); err != nil {
		return Order{}, err
	}
	if started.Settled != nil {
		return s.settled(ctx, buyer, placed.ID, *started.Settled)
	}
	return Order{
		ID: placed.ID, Status: "pending", Kind: "resale", EventID: c.EventID, EventName: c.EventName, DateID: c.DateID,
		StartsAt: c.StartsAt, EndsAt: c.EndsAt, TierID: c.TierID, TierName: c.TierName, Quantity: 1,
		UnitPrice: Price{BaseKobo: price, FeeKobo: fee, TotalKobo: price + fee}, AddOns: []OrderAddOn{}, TotalKobo: price + fee,
		Currency: c.Currency, ExpiresAt: &expires, TicketIDs: []string{}, CreatedAt: placed.CreatedAt,
		Payment: &Payment{Reference: reference, AuthorizationURL: started.AuthorizationURL, AccessCode: started.AccessCode},
	}, nil
}

var lagosTime = func() *time.Location {
	location, err := time.LoadLocation("Africa/Lagos")
	if err != nil {
		return time.FixedZone("WAT", 3600)
	}
	return location
}()
