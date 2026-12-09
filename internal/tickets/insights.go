package tickets

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

// The organizer's view of an event's sales, free for every host. Only the
// organizer: door staff check tickets in, but sales and the guest list
// (with names) are the organizer's.

type Sale struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Status   string `json:"status"`
	Quantity int16  `json:"quantity"`
	// TotalKobo is what the buyer paid; OrganizerKobo is the organizer's
	// share of it (nothing for a resale, which pays its seller).
	TotalKobo     int64     `json:"totalKobo"`
	OrganizerKobo int64     `json:"organizerKobo"`
	AddOnsKobo    int64     `json:"addOnsKobo"`
	DiscountKobo  int64     `json:"discountKobo"`
	PromoCode     string    `json:"promoCode,omitempty"`
	SoldAt        time.Time `json:"soldAt"`
	DateID        string    `json:"dateId"`
	StartsAt      time.Time `json:"startsAt"`
	TierName      string    `json:"tierName"`
	BuyerName     string    `json:"buyerName"`
	BuyerHandle   *string   `json:"buyerHandle"`
}

type SalesPage struct {
	Items []Sale `json:"items"`
	Next  string `json:"next"`
}

func presentSale(row ticketsdb.EventSalesRow) Sale {
	sale := Sale{
		ID: row.ID, Kind: row.Kind, Status: row.Status, Quantity: row.Quantity, TotalKobo: row.TotalKobo,
		AddOnsKobo: row.AddOnsKobo, DiscountKobo: row.UnitDiscountKobo * int64(row.Quantity), PromoCode: row.PromoCode,
		SoldAt: row.SoldAt, DateID: row.DateID, StartsAt: row.StartsAt, TierName: row.TierName,
		BuyerName: row.BuyerName, BuyerHandle: row.BuyerHandle,
	}
	if row.Kind != "resale" && row.Status == "paid" {
		sale.OrganizerKobo = row.TotalKobo - row.VeraFeeKobo
	}
	return sale
}

func optional(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

// Sales lists an event's sales, newest first. Two queries.
func (s *Service) Sales(ctx context.Context, organizer auth.Principal, eventID, dateID, page string, limit int) (SalesPage, error) {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return SalesPage{}, err
	}
	beforeAt, beforeID, err := cursor.Decode(page)
	if err != nil {
		return SalesPage{}, apierr.BadRequest("VALIDATION_FAILED", "That page link has expired. Start from the top.")
	}
	limit = min(max(limit, 1), 100)
	rows, err := s.queries.EventSales(ctx, ticketsdb.EventSalesParams{
		EventID: eventID, DateID: optional(dateID), BeforeAt: beforeAt, BeforeID: beforeID, Max: int32(limit) + 1, // #nosec G115 -- 1..101
	})
	if err != nil {
		return SalesPage{}, err
	}
	out := SalesPage{Items: make([]Sale, 0, len(rows))}
	for i, row := range rows {
		if i == limit {
			last := rows[i-1]
			out.Next = cursor.Encode(last.SoldAt, last.ID)
			break
		}
		out.Items = append(out.Items, presentSale(row))
	}
	return out, nil
}

type Insights struct {
	TicketsSold   int32           `json:"ticketsSold"`
	CheckedIn     int32           `json:"checkedIn"`
	Buyers        int32           `json:"buyers"`
	GrossKobo     int64           `json:"grossKobo"`
	EarningsKobo  int64           `json:"earningsKobo"`
	AddOnsKobo    int64           `json:"addOnsKobo"`
	DiscountsKobo int64           `json:"discountsKobo"`
	RefundedKobo  int64           `json:"refundedKobo"`
	Resales       int32           `json:"resales"`
	ResaleKobo    int64           `json:"resaleKobo"`
	Saves         int32           `json:"saves"`
	Tiers         json.RawMessage `json:"tiers"`
	Dates         json.RawMessage `json:"dates"`
	ByDay         json.RawMessage `json:"byDay"`
}

// Insights is an event's numbers (or one date's). Two queries.
func (s *Service) Insights(ctx context.Context, organizer auth.Principal, eventID, dateID string) (Insights, error) {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return Insights{}, err
	}
	row, err := s.queries.EventInsights(ctx, ticketsdb.EventInsightsParams{EventID: eventID, DateID: optional(dateID)})
	if err != nil {
		return Insights{}, err
	}
	return Insights{
		TicketsSold: row.TicketsSold, CheckedIn: row.CheckedIn, Buyers: row.Buyers, GrossKobo: row.GrossKobo,
		EarningsKobo: row.EarningsKobo, AddOnsKobo: row.AddOnsKobo, DiscountsKobo: row.DiscountsKobo,
		RefundedKobo: row.RefundedKobo, Resales: row.Resales, ResaleKobo: row.ResaleKobo, Saves: row.Saves,
		Tiers: row.Tiers, Dates: row.Dates, ByDay: row.ByDay,
	}, nil
}

// ---- exports ----

// safeCell stops a spreadsheet treating a cell as a formula (a name like
// "=HYPERLINK(...)" typed by a buyer).
func safeCell(value string) string {
	if value != "" && strings.ContainsRune("=+-@\t\r", rune(value[0])) {
		return "'" + value
	}
	return value
}

func handleOf(handle *string) string {
	if handle == nil {
		return ""
	}
	return "@" + *handle
}

func lagosStamp(t time.Time) string { return t.In(lagosTime).Format("2006-01-02 15:04") }

// ExportAttendees writes everyone holding a ticket as CSV.
func (s *Service) ExportAttendees(ctx context.Context, organizer auth.Principal, eventID, dateID string, w io.Writer) error {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return err
	}
	rows, err := s.queries.EventAttendees(ctx, ticketsdb.EventAttendeesParams{EventID: eventID, DateID: optional(dateID)})
	if err != nil {
		return err
	}
	out := csv.NewWriter(w)
	if err := out.Write([]string{"Ticket code", "Name on ticket", "Holder", "Handle", "Tier", "Date (Lagos)", "Checked in (Lagos)"}); err != nil {
		return err
	}
	for _, row := range rows {
		checkedIn := ""
		if row.UsedAt != nil {
			checkedIn = lagosStamp(*row.UsedAt)
		}
		if err := out.Write([]string{row.Code, safeCell(row.AttendeeName), safeCell(row.HolderName), safeCell(handleOf(row.HolderHandle)),
			safeCell(row.TierName), lagosStamp(row.StartsAt), checkedIn}); err != nil {
			return err
		}
	}
	out.Flush()
	return out.Error()
}

// ExportSales writes every sale as CSV, money in naira.
func (s *Service) ExportSales(ctx context.Context, organizer auth.Principal, eventID, dateID string, w io.Writer) error {
	if _, err := s.owner(ctx, organizer, eventID); err != nil {
		return err
	}
	rows, err := s.queries.EventSales(ctx, ticketsdb.EventSalesParams{EventID: eventID, DateID: optional(dateID), Max: 50000})
	if err != nil {
		return err
	}
	naira := func(kobo int64) string { return fmt.Sprintf("%d.%02d", kobo/100, kobo%100) }
	out := csv.NewWriter(w)
	if err := out.Write([]string{"Order", "Sold at (Lagos)", "Kind", "Status", "Buyer", "Handle", "Tier", "Date (Lagos)",
		"Quantity", "Paid (NGN)", "Your share (NGN)", "Extras (NGN)", "Discount (NGN)", "Promo code"}); err != nil {
		return err
	}
	for _, row := range rows {
		sale := presentSale(row)
		if err := out.Write([]string{sale.ID, lagosStamp(sale.SoldAt), sale.Kind, sale.Status, safeCell(sale.BuyerName),
			safeCell(handleOf(sale.BuyerHandle)), safeCell(sale.TierName), lagosStamp(sale.StartsAt), fmt.Sprint(sale.Quantity),
			naira(sale.TotalKobo), naira(sale.OrganizerKobo), naira(sale.AddOnsKobo), naira(sale.DiscountKobo), safeCell(sale.PromoCode)}); err != nil {
			return err
		}
	}
	out.Flush()
	return out.Error()
}
