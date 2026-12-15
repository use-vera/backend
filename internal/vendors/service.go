// Package vendors is independent sellers at events. Phase 1: a vendor's
// profile and catalogue, the directory organisers search, each event's
// stall plan, invitations and requests, and the vendor paying the stall
// fee (the fee to the organiser, Vera's 5% + ₦100 on top).
package vendors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/vendors/vendorsdb"
)

// Categories a vendor can sell in, and a stall type can be for.
var Categories = []string{"food", "drinks", "fashion", "art", "beauty", "services", "other"}

// ItemKinds decide how an order is handed over (phase 2).
var ItemKinds = []string{"made_to_order", "ready_stock", "service"}

const (
	maxItems    = 100
	maxVariants = 20
	maxPhotos   = 8
	// Vera's fee on a stall: 5% of the stall fee plus ₦100, paid by the
	// vendor on top. Paystack's charge comes out of it.
	veraFeeBps       = 500
	veraFeeFlatKobo  = 10_000
	directoryPerPage = 24
)

var (
	errNoVendor        = apierr.New(404, "VENDOR_NOT_FOUND", "Set up your vendor profile first.")
	errVendorNotFound  = apierr.New(404, "VENDOR_NOT_FOUND", "That vendor doesn't exist.")
	errItemNotFound    = apierr.New(404, "ITEM_NOT_FOUND", "That item doesn't exist.")
	errEventNotFound   = apierr.New(404, "EVENT_NOT_FOUND", "That event doesn't exist.")
	errStallNotFound   = apierr.New(404, "STALL_NOT_FOUND", "That stall doesn't exist.")
	errNoPayments      = apierr.New(503, "PAYMENTS_UNAVAILABLE", "Payments aren't available right now. Try again later.")
	errNotYourEvent    = apierr.New(403, "NOT_EVENT_OWNER", "Only the event's organiser can do that.")
	errNoPlan          = apierr.Conflict("NO_STALL_PLAN", "Plan the event's stalls before inviting vendors.")
	errStallTypeGone   = apierr.BadRequest("STALL_TYPE_NOT_FOUND", "That stall type isn't part of this event's plan.")
	errTypeFull        = apierr.Conflict("STALLS_FULL", "Every stall of that type has been taken.")
	errAlreadyTalking  = apierr.Conflict("ALREADY_IN_TOUCH", "This vendor already has an invitation, request or stall at this event.")
	errWrongStage      = apierr.Conflict("WRONG_STAGE", "That can't be done at this stage.")
	errEventStarted    = apierr.Conflict("EVENT_STARTED", "The event has started, so this can't change now.")
	errEventNotLive    = apierr.Conflict("EVENT_NOT_LIVE", "Publish the event before inviting vendors.")
	errRequestsClosed  = apierr.Conflict("REQUESTS_CLOSED", "This event isn't taking requests from vendors.")
	errOwnEvent        = apierr.Conflict("OWN_EVENT", "You can't have a stall at your own event.")
	errPayByPassed     = apierr.Conflict("PAY_BY_PASSED", "The date to accept and pay by has passed.")
	errPaymentNotFound = apierr.New(404, "PAYMENT_NOT_FOUND", "There's no payment for this stall yet.")
)

// Notifier sends in-app and push notifications in a transaction.
type Notifier interface {
	Send(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) (int, error)
}

// EmailQueue queues an email in a transaction.
type EmailQueue interface {
	EnqueueEmail(ctx context.Context, tx pgx.Tx, message mail.Message) error
}

type Service struct {
	pool       *pgxpool.Pool
	queries    *vendorsdb.Queries
	paystack   *payments.Gateway
	notifier   Notifier
	emails     EmailQueue
	returnURLs []string
	now        func() time.Time
}

type Options struct {
	Pool       *pgxpool.Pool
	Paystack   *payments.Gateway
	Notifier   Notifier
	Emails     EmailQueue
	ReturnURLs []string
}

func NewService(o Options) *Service {
	return &Service{pool: o.Pool, queries: vendorsdb.New(o.Pool), paystack: o.Paystack, notifier: o.Notifier, emails: o.Emails, returnURLs: o.ReturnURLs, now: time.Now}
}

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

// VeraFee is Vera's fee on a stall fee, rounded to the kobo. Free stalls
// cost nothing.
func VeraFee(feeKobo int64) int64 {
	if feeKobo <= 0 {
		return 0
	}
	return (feeKobo*veraFeeBps+5_000)/10_000 + veraFeeFlatKobo
}

func cleanText(value string, min, max int, field string) (string, error) {
	value = strings.TrimSpace(value)
	if strings.ContainsRune(value, 0) || !utf8.ValidString(value) {
		return "", invalid(field, "That has characters we can't keep.")
	}
	if n := utf8.RuneCountInString(value); n < min || n > max {
		if min > 0 && n < min {
			return "", invalid(field, fmt.Sprintf("Write at least %d characters.", min))
		}
		return "", invalid(field, fmt.Sprintf("Up to %d characters.", max))
	}
	return value, nil
}

// picture accepts only pictures uploaded to Vera's Cloudinary.
func picture(raw, field string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "res.cloudinary.com" || len(raw) > 600 {
		return "", invalid(field, "That picture isn't hosted by Vera.")
	}
	return raw, nil
}

// ---- Vendor profiles ----

type Vendor struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Bio         string    `json:"bio"`
	City        string    `json:"city"`
	Categories  []string  `json:"categories"`
	LogoURL     string    `json:"logoUrl"`
	Photos      []string  `json:"photos"`
	Instagram   string    `json:"instagram"`
	StallsCount int32     `json:"stallsCount"`
	Shortlisted bool      `json:"shortlisted"`
	CreatedAt   time.Time `json:"createdAt"`
}

func presentVendor(v vendorsdb.Vendor) Vendor {
	return Vendor{ID: v.ID, Name: v.Name, Bio: v.Bio, City: v.City, Categories: v.Categories, LogoURL: v.LogoUrl,
		Photos: v.Photos, Instagram: v.Instagram, CreatedAt: v.CreatedAt}
}

type VendorInput struct {
	Name       string   `json:"name"`
	Bio        string   `json:"bio"`
	City       string   `json:"city"`
	Categories []string `json:"categories"`
	LogoURL    string   `json:"logoUrl"`
	Photos     []string `json:"photos"`
	Instagram  string   `json:"instagram"`
}

func (in VendorInput) clean() (vendorsdb.UpsertVendorParams, error) {
	var out vendorsdb.UpsertVendorParams
	var err error
	if out.Name, err = cleanText(in.Name, 2, 80, "name"); err != nil {
		return out, err
	}
	if out.Bio, err = cleanText(in.Bio, 0, 600, "bio"); err != nil {
		return out, err
	}
	if out.City, err = cleanText(in.City, 0, 60, "city"); err != nil {
		return out, err
	}
	if len(in.Categories) < 1 || len(in.Categories) > 4 {
		return out, invalid("categories", "Pick one to four categories.")
	}
	for _, c := range in.Categories {
		if !slices.Contains(Categories, c) {
			return out, invalid("categories", "Categories are food, drinks, fashion, art, beauty, services or other.")
		}
		if !slices.Contains(out.Categories, c) {
			out.Categories = append(out.Categories, c)
		}
	}
	if out.LogoUrl, err = picture(in.LogoURL, "logoUrl"); err != nil {
		return out, err
	}
	if len(in.Photos) > maxPhotos {
		return out, invalid("photos", fmt.Sprintf("Up to %d photos.", maxPhotos))
	}
	out.Photos = []string{}
	for _, p := range in.Photos {
		cleaned, err := picture(p, "photos")
		if err != nil {
			return out, err
		}
		if cleaned != "" {
			out.Photos = append(out.Photos, cleaned)
		}
	}
	handle := strings.TrimPrefix(strings.TrimSpace(in.Instagram), "@")
	if len(handle) > 30 || strings.ContainsAny(handle, " /?#") {
		return out, invalid("instagram", "Just the Instagram handle, like adaskitchen.")
	}
	out.Instagram = handle
	return out, nil
}

// SaveMyVendor creates or updates the caller's vendor profile.
func (s *Service) SaveMyVendor(ctx context.Context, owner auth.Principal, in VendorInput) (Vendor, error) {
	params, err := in.clean()
	if err != nil {
		return Vendor{}, err
	}
	params.OwnerID = owner.UserID
	v, err := s.queries.UpsertVendor(ctx, params)
	if err != nil {
		return Vendor{}, err
	}
	return presentVendor(v), nil
}

func (s *Service) myVendor(ctx context.Context, owner auth.Principal) (vendorsdb.Vendor, error) {
	v, err := s.queries.MyVendor(ctx, owner.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, errNoVendor
	}
	return v, err
}

// MyVendor is the caller's vendor profile and catalogue.
func (s *Service) MyVendor(ctx context.Context, owner auth.Principal) (VendorPage, error) {
	v, err := s.myVendor(ctx, owner)
	if err != nil {
		return VendorPage{}, err
	}
	items, err := s.items(ctx, v.ID)
	if err != nil {
		return VendorPage{}, err
	}
	return VendorPage{Vendor: presentVendor(v), Items: items}, nil
}

// VendorPage is a vendor with their catalogue.
type VendorPage struct {
	Vendor Vendor `json:"vendor"`
	Items  []Item `json:"items"`
}

// Profile is a vendor as an organiser sees them.
func (s *Service) Profile(ctx context.Context, viewer auth.Principal, vendorID string) (VendorPage, error) {
	row, err := s.queries.VendorProfile(ctx, vendorsdb.VendorProfileParams{ViewerID: viewer.UserID, ID: vendorID})
	if errors.Is(err, pgx.ErrNoRows) {
		return VendorPage{}, errVendorNotFound
	}
	if err != nil {
		return VendorPage{}, err
	}
	items, err := s.items(ctx, row.ID)
	if err != nil {
		return VendorPage{}, err
	}
	v := Vendor{ID: row.ID, Name: row.Name, Bio: row.Bio, City: row.City, Categories: row.Categories, LogoURL: row.LogoUrl,
		Photos: row.Photos, Instagram: row.Instagram, StallsCount: row.StallsCount, Shortlisted: row.Shortlisted, CreatedAt: row.CreatedAt}
	return VendorPage{Vendor: v, Items: items}, nil
}

// ---- The catalogue ----

type Variant struct {
	ID    string `json:"id,omitempty"`
	Name  string `json:"name"`
	Stock *int32 `json:"stock"`
	// StockWas, when saving, is the count the vendor was looking at, so a
	// sale made while they were editing isn't undone.
	StockWas *int32 `json:"stockWas,omitempty"`
}

type Item struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	PhotoURL    string    `json:"photoUrl"`
	PriceKobo   int64     `json:"priceKobo"`
	AdultOnly   bool      `json:"adultOnly"`
	SortOrder   int32     `json:"sortOrder"`
	Variants    []Variant `json:"variants"`
}

func (s *Service) items(ctx context.Context, vendorID string) ([]Item, error) {
	rows, err := s.queries.VendorItems(ctx, vendorID)
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(rows))
	for _, r := range rows {
		item := Item{ID: r.ID, Kind: r.Kind, Name: r.Name, Description: r.Description, PhotoURL: r.PhotoUrl, PriceKobo: r.PriceKobo,
			AdultOnly: r.AdultOnly, SortOrder: r.SortOrder}
		if err := json.Unmarshal(r.Variants, &item.Variants); err != nil {
			return nil, fmt.Errorf("vendors: reading variants of %s: %w", r.ID, err)
		}
		out = append(out, item)
	}
	return out, nil
}

type ItemInput struct {
	Kind        string    `json:"kind"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	PhotoURL    string    `json:"photoUrl"`
	PriceKobo   int64     `json:"priceKobo"`
	AdultOnly   bool      `json:"adultOnly"`
	SortOrder   int32     `json:"sortOrder"`
	Variants    []Variant `json:"variants"`
}

type cleanItem struct {
	params vendorsdb.CreateItemParams
	names  []string
	stocks []int32
	were   []int32
}

func (in ItemInput) clean() (cleanItem, error) {
	var out cleanItem
	var err error
	if !slices.Contains(ItemKinds, in.Kind) {
		return out, invalid("kind", "kind is made_to_order, ready_stock or service.")
	}
	p := vendorsdb.CreateItemParams{Kind: in.Kind, AdultOnly: in.AdultOnly, SortOrder: in.SortOrder, PriceKobo: in.PriceKobo}
	if p.Name, err = cleanText(in.Name, 1, 80, "name"); err != nil {
		return out, err
	}
	if p.Description, err = cleanText(in.Description, 0, 400, "description"); err != nil {
		return out, err
	}
	if p.PhotoUrl, err = picture(in.PhotoURL, "photoUrl"); err != nil {
		return out, err
	}
	if in.PriceKobo < 10_000 || in.PriceKobo > 100_000_000 {
		return out, invalid("priceKobo", "Prices run from ₦100 to ₦1,000,000.")
	}
	variants := in.Variants
	if len(variants) == 0 {
		variants = []Variant{{Name: "Standard"}}
	}
	if len(variants) > maxVariants {
		return out, invalid("variants", fmt.Sprintf("Up to %d options.", maxVariants))
	}
	seen := map[string]bool{}
	for _, v := range variants {
		name, err := cleanText(v.Name, 1, 40, "variants")
		if err != nil {
			return out, err
		}
		if seen[strings.ToLower(name)] {
			return out, invalid("variants", "Each option needs its own name.")
		}
		seen[strings.ToLower(name)] = true
		stock := int32(-1)
		if v.Stock != nil {
			if *v.Stock < 0 || *v.Stock > 100_000 {
				return out, invalid("variants", "Stock runs from 0 to 100,000.")
			}
			stock = *v.Stock
		}
		// Only ready stock is counted; food and services use a sold-out switch.
		if in.Kind != "ready_stock" {
			stock = -1
		}
		was := int32(-1)
		if v.StockWas != nil && *v.StockWas >= 0 && *v.StockWas <= 100_000 {
			was = *v.StockWas
		}
		out.names = append(out.names, name)
		out.stocks = append(out.stocks, stock)
		out.were = append(out.were, was)
	}
	out.params = p
	return out, nil
}

// AddItem adds an item to the caller's catalogue.
func (s *Service) AddItem(ctx context.Context, owner auth.Principal, in ItemInput) (Item, error) {
	v, err := s.myVendor(ctx, owner)
	if err != nil {
		return Item{}, err
	}
	item, err := in.clean()
	if err != nil {
		return Item{}, err
	}
	count, err := s.queries.CountItems(ctx, v.ID)
	if err != nil {
		return Item{}, err
	}
	if count >= maxItems {
		return Item{}, apierr.Conflict("TOO_MANY_ITEMS", fmt.Sprintf("A catalogue holds up to %d items.", maxItems))
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	item.params.VendorID = v.ID
	id, err := queries.CreateItem(ctx, item.params)
	if err != nil {
		return Item{}, err
	}
	if err := queries.ReplaceVariants(ctx, vendorsdb.ReplaceVariantsParams{ItemID: id, Names: item.names, Stocks: item.stocks, StockWas: item.were}); err != nil {
		return Item{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Item{}, err
	}
	return s.item(ctx, v.ID, id)
}

// UpdateItem changes an item in the caller's catalogue.
func (s *Service) UpdateItem(ctx context.Context, owner auth.Principal, itemID string, in ItemInput) (Item, error) {
	v, err := s.myVendor(ctx, owner)
	if err != nil {
		return Item{}, err
	}
	item, err := in.clean()
	if err != nil {
		return Item{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	p := item.params
	n, err := queries.UpdateItem(ctx, vendorsdb.UpdateItemParams{Kind: p.Kind, Name: p.Name, Description: p.Description, PhotoUrl: p.PhotoUrl,
		PriceKobo: p.PriceKobo, AdultOnly: p.AdultOnly, SortOrder: p.SortOrder, ID: itemID, VendorID: v.ID})
	if err != nil {
		return Item{}, err
	}
	if n == 0 {
		return Item{}, errItemNotFound
	}
	if err := queries.ReplaceVariants(ctx, vendorsdb.ReplaceVariantsParams{ItemID: itemID, Names: item.names, Stocks: item.stocks, StockWas: item.were}); err != nil {
		return Item{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Item{}, err
	}
	return s.item(ctx, v.ID, itemID)
}

// RemoveItem takes an item out of the catalogue.
func (s *Service) RemoveItem(ctx context.Context, owner auth.Principal, itemID string) error {
	v, err := s.myVendor(ctx, owner)
	if err != nil {
		return err
	}
	n, err := s.queries.ArchiveItem(ctx, vendorsdb.ArchiveItemParams{ID: itemID, VendorID: v.ID})
	if err != nil {
		return err
	}
	if n == 0 {
		return errItemNotFound
	}
	return nil
}

func (s *Service) item(ctx context.Context, vendorID, itemID string) (Item, error) {
	items, err := s.items(ctx, vendorID)
	if err != nil {
		return Item{}, err
	}
	for _, it := range items {
		if it.ID == itemID {
			return it, nil
		}
	}
	return Item{}, errItemNotFound
}

// ---- The directory and shortlist ----

type DirectoryQuery struct {
	Q             string
	Category      string
	City          string
	ShortlistOnly bool
	Page          int
}

type Directory struct {
	Items   []Vendor `json:"items"`
	Page    int      `json:"page"`
	HasMore bool     `json:"hasMore"`
}

// Search is the vendor directory organisers browse.
func (s *Service) Search(ctx context.Context, viewer auth.Principal, q DirectoryQuery) (Directory, error) {
	if q.Category != "" && !slices.Contains(Categories, q.Category) {
		return Directory{}, invalid("category", "That isn't a vendor category.")
	}
	page := max(q.Page, 1)
	if page > 20 {
		return Directory{}, invalid("page", "Narrow the search to see more.")
	}
	term, _ := cleanText(q.Q, 0, 60, "q")
	city, _ := cleanText(q.City, 0, 60, "city")
	rows, err := s.queries.SearchVendors(ctx, vendorsdb.SearchVendorsParams{
		ViewerID: viewer.UserID, Q: term, Category: q.Category, City: city, ShortlistedOnly: q.ShortlistOnly,
		RowLimit: directoryPerPage + 1, RowOffset: int32((page - 1) * directoryPerPage), // #nosec G115 -- page is 1..20
	})
	if err != nil {
		return Directory{}, err
	}
	out := Directory{Items: make([]Vendor, 0, len(rows)), Page: page}
	if len(rows) > directoryPerPage {
		rows, out.HasMore = rows[:directoryPerPage], true
	}
	for _, r := range rows {
		out.Items = append(out.Items, Vendor{ID: r.ID, Name: r.Name, City: r.City, Categories: r.Categories, LogoURL: r.LogoUrl,
			Photos: r.Photos, StallsCount: r.StallsCount, Shortlisted: r.Shortlisted})
	}
	return out, nil
}

// Shortlist adds or removes a vendor from the organiser's shortlist.
func (s *Service) Shortlist(ctx context.Context, organizer auth.Principal, vendorID string, on bool) error {
	if _, err := s.queries.VendorProfile(ctx, vendorsdb.VendorProfileParams{ViewerID: organizer.UserID, ID: vendorID}); errors.Is(err, pgx.ErrNoRows) {
		return errVendorNotFound
	} else if err != nil {
		return err
	}
	if on {
		return s.queries.AddToShortlist(ctx, vendorsdb.AddToShortlistParams{OrganizerID: organizer.UserID, VendorID: vendorID})
	}
	return s.queries.RemoveFromShortlist(ctx, vendorsdb.RemoveFromShortlistParams{OrganizerID: organizer.UserID, VendorID: vendorID})
}
