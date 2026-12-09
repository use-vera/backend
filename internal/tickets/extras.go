package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

var errNotHost = apierr.Forbidden("Only the event's organizer can do that.")

// owner loads an event its organizer manages. A draft doesn't exist for
// anyone else; a live event does, but isn't theirs to change.
func (s *Service) owner(ctx context.Context, organizer auth.Principal, eventID string) (ticketsdb.EventOwnerRow, error) {
	row, err := s.queries.EventOwner(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, errEventNotFound
	}
	if err != nil {
		return row, err
	}
	if row.OrganizerID != organizer.UserID {
		if row.Status == "draft" {
			return row, errEventNotFound
		}
		return row, errNotHost
	}
	return row, nil
}

func text(field, raw string, minLength, maxLength int) (string, error) {
	value := strings.TrimSpace(raw)
	if n := utf8.RuneCountInString(value); n < minLength || n > maxLength || strings.ContainsRune(value, 0) {
		return "", invalid(field, fmt.Sprintf("Use %d to %d characters.", minLength, maxLength))
	}
	return value, nil
}

// ---- add-ons ----

type VariantInput struct {
	ID    *string `json:"id"`
	Name  string  `json:"name"`
	Stock int32   `json:"stock"`
}

type AddOnInput struct {
	ID                *string        `json:"id"`
	Name              string         `json:"name"`
	Description       string         `json:"description"`
	PriceKobo         int64          `json:"priceKobo"`
	Redemption        string         `json:"redemption"`
	Location          string         `json:"location"`
	MaxPerTicket      int16          `json:"maxPerTicket"`
	TransfersOnResale *bool          `json:"transfersOnResale"`
	Active            *bool          `json:"active"`
	Variants          []VariantInput `json:"variants"`
}

type VariantView struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Stock int32  `json:"stock"`
	// Taken is the most gone on any one date (sold or held); stock can't drop below it.
	Taken   int32 `json:"taken"`
	Sold    int32 `json:"sold"`
	Ordered bool  `json:"ordered"`
}

type AddOnView struct {
	ID                string        `json:"id"`
	Name              string        `json:"name"`
	Description       string        `json:"description"`
	PriceKobo         int64         `json:"priceKobo"`
	Redemption        string        `json:"redemption"`
	Location          string        `json:"location"`
	MaxPerTicket      int16         `json:"maxPerTicket"`
	TransfersOnResale bool          `json:"transfersOnResale"`
	Active            bool          `json:"active"`
	Variants          []VariantView `json:"variants"`
}

func (s *Service) AddOns(ctx context.Context, organizer auth.Principal, eventID string) ([]AddOnView, error) {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return nil, err
	}
	return s.addOnViews(ctx, eventID)
}

func (s *Service) addOnViews(ctx context.Context, eventID string) ([]AddOnView, error) {
	rows, err := s.queries.AddOnsForOrganizer(ctx, eventID)
	if err != nil {
		return nil, err
	}
	views := make([]AddOnView, 0, len(rows))
	for _, row := range rows {
		view := AddOnView{ID: row.ID, Name: row.Name, Description: row.Description, PriceKobo: row.PriceKobo, Redemption: row.Redemption,
			Location: row.Location, MaxPerTicket: row.MaxPerTicket, TransfersOnResale: row.TransfersOnResale, Active: row.Active}
		if err := json.Unmarshal(row.Variants, &view.Variants); err != nil {
			return nil, fmt.Errorf("tickets: reading variants: %w", err)
		}
		views = append(views, view)
	}
	return views, nil
}

type addOnRow struct {
	ID                string       `json:"id"`
	Name              string       `json:"name"`
	Description       string       `json:"description"`
	PriceKobo         int64        `json:"price_kobo"`
	Redemption        string       `json:"redemption"`
	Location          string       `json:"location"`
	MaxPerTicket      int16        `json:"max_per_ticket"`
	TransfersOnResale bool         `json:"transfers_on_resale"`
	Active            bool         `json:"active"`
	SortOrder         int          `json:"sort_order"`
	Variants          []variantRow `json:"variants"`
}

type variantRow struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Stock     int32  `json:"stock"`
	SortOrder int    `json:"sort_order"`
}

// SetAddOns makes the event's add-ons exactly the list given. Keep one by
// sending its id. Something anyone has ordered can't be removed (turn it off
// with active: false instead), and stock can't drop below what's gone.
func (s *Service) SetAddOns(ctx context.Context, organizer auth.Principal, eventID string, input []AddOnInput) ([]AddOnView, error) {
	if len(input) > 20 {
		return nil, invalid("addOns", "Up to 20 add-ons.")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return nil, err
	}
	current, err := queries.AddOnsForOrganizer(ctx, eventID)
	if err != nil {
		return nil, err
	}
	knownAddOns := map[string]bool{}
	knownVariants := map[string]VariantView{}
	for _, row := range current {
		knownAddOns[row.ID] = true
		var variants []VariantView
		if err := json.Unmarshal(row.Variants, &variants); err != nil {
			return nil, err
		}
		for _, v := range variants {
			knownVariants[v.ID] = v
		}
	}

	rows := make([]addOnRow, 0, len(input))
	keptVariants := map[string]bool{}
	for i, in := range input {
		row := addOnRow{SortOrder: i, MaxPerTicket: in.MaxPerTicket, TransfersOnResale: true, Active: true}
		if in.ID != nil {
			id := strings.ToLower(*in.ID)
			if !knownAddOns[id] {
				return nil, invalid("addOns.id", "That add-on doesn't belong to this event.")
			}
			row.ID = id
		} else if row.ID, err = secure.NewUUID(); err != nil {
			return nil, err
		}
		if row.Name, err = text("addOns.name", in.Name, 1, 60); err != nil {
			return nil, err
		}
		if row.Description, err = text("addOns.description", in.Description, 0, 180); err != nil {
			return nil, err
		}
		if row.Location, err = text("addOns.location", in.Location, 0, 120); err != nil {
			return nil, err
		}
		if in.PriceKobo < 0 || in.PriceKobo > 1_000_000_000 || in.PriceKobo%100 != 0 {
			return nil, invalid("addOns.priceKobo", "A price in whole naira, up to ₦10,000,000.")
		}
		row.PriceKobo = in.PriceKobo
		switch in.Redemption {
		case "":
			row.Redemption = "door"
		case "door", "desk", "none":
			row.Redemption = in.Redemption
		default:
			return nil, invalid("addOns.redemption", "Collected at the door, the desk, or nowhere (none).")
		}
		if row.MaxPerTicket == 0 {
			row.MaxPerTicket = 1
		}
		if row.MaxPerTicket < 1 || row.MaxPerTicket > 20 {
			return nil, invalid("addOns.maxPerTicket", "Allow 1 to 20 per ticket.")
		}
		if in.TransfersOnResale != nil {
			row.TransfersOnResale = *in.TransfersOnResale
		}
		if in.Active != nil {
			row.Active = *in.Active
		}
		if len(in.Variants) == 0 || len(in.Variants) > 20 {
			return nil, invalid("addOns.variants", "Give each add-on 1 to 20 variants (one with no name if it has no sizes).")
		}
		names := map[string]bool{}
		for j, v := range in.Variants {
			variant := variantRow{SortOrder: j, Stock: v.Stock}
			if variant.Name, err = text("addOns.variants.name", v.Name, 0, 40); err != nil {
				return nil, err
			}
			if names[strings.ToLower(variant.Name)] {
				return nil, invalid("addOns.variants.name", "Each variant needs its own name.")
			}
			names[strings.ToLower(variant.Name)] = true
			if v.Stock < 0 || v.Stock > 200000 {
				return nil, invalid("addOns.variants.stock", "Stock is 0 to 200,000.")
			}
			if v.ID != nil {
				id := strings.ToLower(*v.ID)
				known, ok := knownVariants[id]
				if !ok {
					return nil, invalid("addOns.variants.id", "That variant doesn't belong to this event.")
				}
				if v.Stock < known.Taken {
					return nil, apierr.Conflict("STOCK_TAKEN", fmt.Sprintf("%d of %s are already sold or held.", known.Taken, row.Name))
				}
				variant.ID = id
				keptVariants[id] = true
			} else if variant.ID, err = secure.NewUUID(); err != nil {
				return nil, err
			}
			row.Variants = append(row.Variants, variant)
		}
		rows = append(rows, row)
	}
	for id, v := range knownVariants {
		if !keptVariants[id] && v.Ordered {
			return nil, apierr.Conflict("ADD_ON_ORDERED", "Someone has ordered that. Turn it off instead of removing it.")
		}
	}

	encoded, _ := json.Marshal(rows) // plain structs; can't fail
	if err := queries.SyncAddOns(ctx, ticketsdb.SyncAddOnsParams{EventID: eventID, AddOns: encoded}); err != nil {
		return nil, err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: organizer.UserID, Action: "event.add_ons_updated", SubjectType: "event", SubjectID: eventID,
		Metadata: map[string]any{"count": len(rows)},
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.addOnViews(ctx, eventID)
}

// ---- promo codes ----

var promoCode = regexp.MustCompile(`^[A-Z0-9-]{3,24}$`)

type PromoInput struct {
	Name          string     `json:"name"`
	Code          string     `json:"code"`
	DiscountType  string     `json:"discountType"`
	DiscountValue int64      `json:"discountValue"`
	AppliesTo     string     `json:"appliesTo"`
	MaxUses       int32      `json:"maxUses"`
	PerUserLimit  int16      `json:"perUserLimit"`
	EndsAt        *time.Time `json:"endsAt"`
	IsPublic      bool       `json:"isPublic"`
}

type PromoView struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Code          string     `json:"code"`
	DiscountType  string     `json:"discountType"`
	DiscountValue int64      `json:"discountValue"`
	AppliesTo     string     `json:"appliesTo"`
	MaxUses       int32      `json:"maxUses"`
	PerUserLimit  int16      `json:"perUserLimit"`
	Uses          int32      `json:"uses"`
	EndsAt        *time.Time `json:"endsAt"`
	IsPublic      bool       `json:"isPublic"`
	Active        bool       `json:"active"`
	CreatedAt     time.Time  `json:"createdAt"`
}

func (s *Service) PromoCodes(ctx context.Context, organizer auth.Principal, eventID string) ([]PromoView, error) {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListPromoCodes(ctx, eventID)
	if err != nil {
		return nil, err
	}
	views := make([]PromoView, 0, len(rows))
	for _, r := range rows {
		views = append(views, PromoView{ID: r.ID, Name: r.Name, Code: r.Code, DiscountType: r.DiscountType, DiscountValue: r.DiscountValue,
			AppliesTo: r.AppliesTo, MaxUses: r.MaxUses, PerUserLimit: r.PerUserLimit, Uses: r.Uses, EndsAt: r.EndsAt,
			IsPublic: r.IsPublic, Active: r.Active, CreatedAt: r.CreatedAt})
	}
	return views, nil
}

func (s *Service) CreatePromoCode(ctx context.Context, organizer auth.Principal, eventID string, in PromoInput) ([]PromoView, error) {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return nil, err
	}
	name, err := text("name", in.Name, 1, 60)
	if err != nil {
		return nil, err
	}
	code := strings.ToUpper(strings.TrimSpace(in.Code))
	if !promoCode.MatchString(code) {
		return nil, invalid("code", "3 to 24 letters, numbers or dashes.")
	}
	switch {
	case in.DiscountType == "percent" && (in.DiscountValue < 1 || in.DiscountValue > 100):
		return nil, invalid("discountValue", "A percentage from 1 to 100.")
	case in.DiscountType == "fixed" && (in.DiscountValue < 100 || in.DiscountValue > 1_000_000_000 || in.DiscountValue%100 != 0):
		return nil, invalid("discountValue", "An amount off in whole naira.")
	case in.DiscountType != "percent" && in.DiscountType != "fixed":
		return nil, invalid("discountType", "percent or fixed.")
	}
	if in.AppliesTo == "" {
		in.AppliesTo = "ticket"
	}
	if in.AppliesTo != "ticket" && in.AppliesTo != "addons" {
		return nil, invalid("appliesTo", "ticket or addons.")
	}
	if in.PerUserLimit == 0 {
		in.PerUserLimit = 1
	}
	if in.PerUserLimit < 1 || in.PerUserLimit > 20 || in.MaxUses < 0 || in.MaxUses > 200000 {
		return nil, invalid("maxUses", "Up to 200,000 uses (0 for no limit) and 1 to 20 per person.")
	}
	id, err := s.queries.CreatePromoCode(ctx, ticketsdb.CreatePromoCodeParams{
		EventID: eventID, Name: name, Code: code, DiscountType: in.DiscountType, DiscountValue: in.DiscountValue,
		AppliesTo: in.AppliesTo, MaxUses: in.MaxUses, PerUserLimit: in.PerUserLimit, EndsAt: in.EndsAt, IsPublic: in.IsPublic,
	})
	if isUnique(err, "") {
		return nil, apierr.Conflict("PROMO_TAKEN", "This event already has that code.")
	}
	if err != nil {
		return nil, err
	}
	if err := audit.Record(ctx, s.pool, audit.Event{ActorID: organizer.UserID, Action: "event.promo_created", SubjectType: "promo_code", SubjectID: id}); err != nil {
		return nil, err
	}
	return s.PromoCodes(ctx, organizer, eventID)
}

type PromoPatch struct {
	Name         *string    `json:"name"`
	Active       *bool      `json:"active"`
	IsPublic     *bool      `json:"isPublic"`
	PerUserLimit *int16     `json:"perUserLimit"`
	MaxUses      *int32     `json:"maxUses"`
	EndsAt       *time.Time `json:"endsAt"`
	ClearEndsAt  bool       `json:"clearEndsAt"`
}

func (s *Service) UpdatePromoCode(ctx context.Context, organizer auth.Principal, eventID, promoID string, in PromoPatch) ([]PromoView, error) {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return nil, err
	}
	if in.Name != nil {
		name, err := text("name", *in.Name, 1, 60)
		if err != nil {
			return nil, err
		}
		in.Name = &name
	}
	if (in.PerUserLimit != nil && (*in.PerUserLimit < 1 || *in.PerUserLimit > 20)) || (in.MaxUses != nil && (*in.MaxUses < 0 || *in.MaxUses > 200000)) {
		return nil, invalid("maxUses", "Up to 200,000 uses (0 for no limit) and 1 to 20 per person.")
	}
	updated, err := s.queries.UpdatePromoCode(ctx, ticketsdb.UpdatePromoCodeParams{
		ID: promoID, EventID: eventID, Name: in.Name, Active: in.Active, IsPublic: in.IsPublic, PerUserLimit: in.PerUserLimit,
		MaxUses: in.MaxUses, SetEndsAt: in.EndsAt != nil || in.ClearEndsAt, EndsAt: in.EndsAt,
	})
	if err != nil {
		return nil, err
	}
	if updated == 0 {
		return nil, apierr.Conflict("PROMO_NOT_UPDATED", "That code doesn't exist, or it's been used more than that.")
	}
	return s.PromoCodes(ctx, organizer, eventID)
}

func (s *Service) DeletePromoCode(ctx context.Context, organizer auth.Principal, eventID, promoID string) ([]PromoView, error) {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return nil, err
	}
	deleted, err := s.queries.DeletePromoCode(ctx, ticketsdb.DeletePromoCodeParams{ID: promoID, EventID: eventID})
	if err != nil {
		return nil, err
	}
	if deleted == 0 {
		return nil, apierr.Conflict("PROMO_USED", "That code has been used. Turn it off instead.")
	}
	return s.PromoCodes(ctx, organizer, eventID)
}

// PromoCheck is what a code would take off one ticket of a tier, before buying.
type PromoCheck struct {
	Code      string `json:"code"`
	AppliesTo string `json:"appliesTo"`
	// UnitPrice is one ticket of the tier with the code, when it applies to tickets.
	UnitPrice *Price `json:"unitPrice,omitempty"`
	// DiscountType and DiscountValue describe it for extras.
	DiscountType  string `json:"discountType"`
	DiscountValue int64  `json:"discountValue"`
}

func (s *Service) CheckPromo(ctx context.Context, buyer auth.Principal, eventID, code string, tierID *string) (PromoCheck, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if !promoCode.MatchString(code) {
		return PromoCheck{}, errPromoInvalid
	}
	p, err := s.queries.PromoPreview(ctx, ticketsdb.PromoPreviewParams{EventID: eventID, Code: code, BuyerID: buyer.UserID, TierID: tierID})
	if errors.Is(err, pgx.ErrNoRows) {
		return PromoCheck{}, errPromoInvalid
	}
	if err != nil {
		return PromoCheck{}, err
	}
	switch {
	case !p.Active || (p.EndsAt != nil && !s.now().Before(*p.EndsAt)):
		return PromoCheck{}, errPromoInvalid
	case p.MaxUses > 0 && p.Uses >= p.MaxUses:
		return PromoCheck{}, errPromoUsedUp
	case p.UsesByBuyer >= int32(p.PerUserLimit):
		return PromoCheck{}, errPromoLimit
	}
	check := PromoCheck{Code: code, AppliesTo: p.AppliesTo, DiscountType: p.DiscountType, DiscountValue: p.DiscountValue}
	if p.AppliesTo == "ticket" && p.TierPriceKobo >= 0 {
		price := priceItem(p.TierPriceKobo, ticketFee(p.PlatformFeeBps, p.PlatformFeeFlatKobo), p.FeeMode, &promo{kind: p.DiscountType, value: p.DiscountValue})
		check.UnitPrice = &price
	}
	return check, nil
}
