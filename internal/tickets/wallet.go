package tickets

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/tickets/ticketsdb"
)

var errTicketNotFound = apierr.New(404, "TICKET_NOT_FOUND", "We couldn't find that ticket.")

func decodeWebhook(raw []byte, out any) error { return json.Unmarshal(raw, out) }

// barcodeFormat leads every barcode, so the format can change later and
// scanners can tell old from new.
const barcodeFormat = 1

// BarcodeLength is the size of a barcode's signed payload.
const BarcodeLength = 37

func uuidBytes(id string) ([]byte, error) {
	raw, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	if err != nil || len(raw) != 16 {
		return nil, fmt.Errorf("tickets: %q is not a uuid", id)
	}
	return raw, nil
}

// Barcode is what the QR code holds: the ticket, its date and its barcode
// version, signed with Vera's ticket key. A door phone holding only the
// public key can tell a genuine ticket for tonight from a forgery, another
// night's ticket or a screenshot from before the ticket was sent on, with
// no network, in well under a millisecond.
func (s *Service) Barcode(ticketID, dateID string, version int32) (string, error) {
	ticket, err := uuidBytes(ticketID)
	if err != nil {
		return "", err
	}
	date, err := uuidBytes(dateID)
	if err != nil {
		return "", err
	}
	payload := make([]byte, 0, BarcodeLength)
	payload = append(payload, barcodeFormat)
	payload = append(payload, ticket...)
	payload = append(payload, date...)
	payload = binary.BigEndian.AppendUint32(payload, uint32(version)) // #nosec G115 -- versions start at 1 and only grow
	return s.signer.Sign(payload), nil
}

type WalletTicket struct {
	ID           string `json:"id"`
	Code         string `json:"code"`
	Barcode      string `json:"barcode"`
	AttendeeName string `json:"attendeeName"`
	TierName     string `json:"tierName"`
	PaidKobo     int64  `json:"paidKobo"`
	OrderID      string `json:"orderId"`
	// State is what the ticket is good for right now: "upcoming" (door not
	// open yet), "open", "used", "expired" (its date is over) or
	// "date_cancelled".
	State             string     `json:"state"`
	UsedAt            *time.Time `json:"usedAt"`
	TicketsValidFrom  time.Time  `json:"validFrom"`
	TicketsValidUntil time.Time  `json:"validUntil"`
}

// WalletDate is one date someone has tickets for, with all of them.
type WalletDate struct {
	EventID   string         `json:"eventId"`
	EventName string         `json:"eventName"`
	ImageURL  string         `json:"imageUrl"`
	DateID    string         `json:"dateId"`
	StartsAt  time.Time      `json:"startsAt"`
	EndsAt    time.Time      `json:"endsAt"`
	Timezone  string         `json:"timezone"`
	VenueName *string        `json:"venueName"`
	Address   string         `json:"address"`
	City      string         `json:"city"`
	Latitude  float64        `json:"latitude"`
	Longitude float64        `json:"longitude"`
	Tickets   []WalletTicket `json:"tickets"`
}

func state(now time.Time, status, dateStatus string, validFrom, validUntil time.Time) string {
	switch {
	case status == "used":
		return "used"
	case dateStatus != "scheduled":
		return "date_cancelled"
	case !now.Before(validUntil):
		return "expired"
	case now.Before(validFrom):
		return "upcoming"
	default:
		return "open"
	}
}

// walletRow is the part of a ticket row that becomes a WalletTicket.
type walletRow struct {
	id, code, status, attendee, tier, orderID, dateID, dateStatus string
	usedAt                                                        *time.Time
	paid                                                          int64
	version                                                       int32
	doorOpens                                                     int32
	startsAt, endsAt                                              time.Time
}

func (s *Service) walletTicket(now time.Time, r walletRow) (WalletTicket, error) {
	barcode, err := s.Barcode(r.id, r.dateID, r.version)
	if err != nil {
		return WalletTicket{}, err
	}
	from, until := events.TicketValidity(events.Window{StartsAt: r.startsAt, EndsAt: r.endsAt}, events.Minutes(r.doorOpens))
	return WalletTicket{
		ID: r.id, Code: r.code, Barcode: barcode, AttendeeName: r.attendee, TierName: r.tier, PaidKobo: r.paid, OrderID: r.orderID,
		State: state(now, r.status, r.dateStatus, from, until), UsedAt: r.usedAt, TicketsValidFrom: from, TicketsValidUntil: until,
	}, nil
}

// Wallet lists someone's tickets grouped by date, in one read. Upcoming are
// dates whose door is still open; past are the rest.
func (s *Service) Wallet(ctx context.Context, holder auth.Principal, upcoming bool) ([]WalletDate, error) {
	now := s.now()
	// A date's door closes a while after it ends (events.TicketValidity), so
	// a date is still "upcoming" while it ended less than that long ago.
	grace := events.DoorStaysOpen()
	rows, err := s.queries.MyTickets(ctx, ticketsdb.MyTicketsParams{
		HolderID: holder.UserID, Upcoming: upcoming, DoorClosesAfter: now.Add(-grace),
	})
	if err != nil {
		return nil, err
	}
	dates := []WalletDate{}
	index := map[string]int{}
	for _, row := range rows {
		i, seen := index[row.DateID]
		if !seen {
			i = len(dates)
			index[row.DateID] = i
			dates = append(dates, WalletDate{
				EventID: row.EventID, EventName: row.EventName, ImageURL: row.ImageUrl, DateID: row.DateID,
				StartsAt: row.StartsAt, EndsAt: row.EndsAt, Timezone: row.Timezone, VenueName: row.VenueName,
				Address: row.Address, City: row.City, Latitude: row.Latitude, Longitude: row.Longitude, Tickets: []WalletTicket{},
			})
		}
		ticket, err := s.walletTicket(now, walletRow{
			id: row.ID, code: row.Code, status: row.Status, attendee: row.AttendeeName, tier: row.TierName, orderID: row.OrderID,
			dateID: row.DateID, dateStatus: row.DateStatus, startsAt: row.StartsAt, endsAt: row.EndsAt, usedAt: row.UsedAt, paid: row.UnitTotalKobo,
			version: row.BarcodeVersion, doorOpens: row.DoorOpensMinutes,
		})
		if err != nil {
			return nil, err
		}
		dates[i].Tickets = append(dates[i].Tickets, ticket)
	}
	return dates, nil
}

// Ticket is one ticket with its date, for its holder only.
func (s *Service) Ticket(ctx context.Context, holder auth.Principal, ticketID string) (WalletDate, error) {
	row, err := s.queries.GetTicket(ctx, ticketsdb.GetTicketParams{ID: ticketID, HolderID: holder.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return WalletDate{}, errTicketNotFound
	}
	if err != nil {
		return WalletDate{}, err
	}
	ticket, err := s.walletTicket(s.now(), walletRow{
		id: row.ID, code: row.Code, status: row.Status, attendee: row.AttendeeName, tier: row.TierName, orderID: row.OrderID,
		dateID: row.DateID, dateStatus: row.DateStatus, startsAt: row.StartsAt, endsAt: row.EndsAt, usedAt: row.UsedAt, paid: row.UnitTotalKobo,
		version: row.BarcodeVersion, doorOpens: row.DoorOpensMinutes,
	})
	if err != nil {
		return WalletDate{}, err
	}
	return WalletDate{
		EventID: row.EventID, EventName: row.EventName, ImageURL: row.ImageUrl, DateID: row.DateID, StartsAt: row.StartsAt, EndsAt: row.EndsAt,
		Timezone: row.Timezone, VenueName: row.VenueName, Address: row.Address, City: row.City, Latitude: row.Latitude, Longitude: row.Longitude,
		Tickets: []WalletTicket{ticket},
	}, nil
}
