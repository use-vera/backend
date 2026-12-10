// Package door is checking tickets in: online in one statement, offline
// from a downloaded list with uploads that are safe to repeat, and the
// phones that do it.
package door

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/door/doordb"
	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/secure"
)

const (
	barcodeFormat = 1
	barcodeLength = 37
	maxBatch      = 500
	// How far ahead of the server a phone's clock may run before its scan
	// times are refused, and how far a sync cursor is wound back so a
	// ticket changed while the last sync ran isn't missed.
	clockSkew   = 5 * time.Minute
	syncOverlap = 5 * time.Second
)

var (
	errNotStaff = apierr.Forbidden("You're not on this event's door.")
	errNotFound = apierr.New(404, "DATE_NOT_FOUND", "We couldn't find that date.")
)

type Service struct {
	pool      *pgxpool.Pool
	queries   *doordb.Queries
	publicKey ed25519.PublicKey
	now       func() time.Time
}

func NewService(pool *pgxpool.Pool, ticketKey ed25519.PrivateKey) *Service {
	return &Service{pool: pool, queries: doordb.New(pool), publicKey: ticketKey.Public().(ed25519.PublicKey), now: time.Now}
}

func staysOpen() time.Duration { return events.DoorStaysOpen() }

// scanned is what a barcode says, once its signature checks out.
type scanned struct {
	ticketID, dateID string
	version          int32
}

func formatUUID(b []byte) string {
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// readBarcode checks a barcode's signature and reads it, with no database.
func (s *Service) readBarcode(barcode string) (scanned, bool) {
	payload, err := secure.VerifySigned(s.publicKey, strings.TrimSpace(barcode))
	if err != nil || len(payload) != barcodeLength || payload[0] != barcodeFormat {
		return scanned{}, false
	}
	return scanned{
		ticketID: formatUUID(payload[1:17]), dateID: formatUUID(payload[17:33]),
		version: int32(binary.BigEndian.Uint32(payload[33:37])), // #nosec G115 -- written from an int32
	}, true
}

// ---- online ----

type DoorAddOn struct {
	// OrderID and VariantID are what POST /events/{id}/add-ons/redeem takes.
	OrderID   string `json:"orderId"`
	VariantID string `json:"variantId"`
	Redeemed  int    `json:"redeemed"`
	Name      string `json:"name"`
	Variant   string `json:"variant"`
	Quantity  int    `json:"quantity"`
	Location  string `json:"location"`
}

type Admitted struct {
	TicketID  string      `json:"ticketId"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	AvatarURL string      `json:"avatarUrl"`
	TierName  string      `json:"tierName"`
	AddOns    []DoorAddOn `json:"addOns"`
}

// Scan is the answer the door shows. Admitted is true when this scan let
// the person in; otherwise Reason says why not:
//
//	forged: not a Vera ticket. wrong_date: another date's ticket.
//	already_in: used already (UsedAt, UsedBy say when and by whom).
//	old_barcode: the ticket was sent on; this is the previous holder's copy.
//	not_valid: refunded or cancelled. too_early / too_late: outside the
//	door window. date_cancelled: this date was called off. unknown_ticket.
type Scan struct {
	Admitted bool   `json:"admitted"`
	Reason   string `json:"reason,omitempty"`
	// Reason "away": how far the holder's phone last said it was from the venue.
	DistanceM *int32     `json:"distanceM,omitempty"`
	Ticket    *Admitted  `json:"ticket,omitempty"`
	Name      string     `json:"name,omitempty"`
	UsedAt    *time.Time `json:"usedAt,omitempty"`
	UsedBy    *string    `json:"usedBy,omitempty"`
}

type ScanInput struct {
	Barcode string `json:"barcode"`
	Code    string `json:"code"`
	// Admit even though the holder's phone says they're away from the venue
	// (staff can see them standing there).
	Override bool `json:"override"`
}

func admitted(id, code, name, avatar, tier string, rawAddOns []byte) (Scan, error) {
	ticket := &Admitted{TicketID: id, Code: code, Name: name, AvatarURL: avatar, TierName: tier, AddOns: []DoorAddOn{}}
	if err := json.Unmarshal(rawAddOns, &ticket.AddOns); err != nil {
		return Scan{}, fmt.Errorf("door: reading add-ons: %w", err)
	}
	return Scan{Admitted: true, Ticket: ticket}, nil
}

// CheckIn checks one ticket in, online. A genuine barcode for this date is
// one database statement; a forged one, or one for another date, never
// reaches the database. Only a refused scan costs a second query, to say why.
func (s *Service) CheckIn(ctx context.Context, staff auth.Principal, dateID string, in ScanInput) (Scan, error) {
	late := staysOpen()
	var ticketID, code *string
	switch {
	case in.Barcode != "":
		read, ok := s.readBarcode(in.Barcode)
		if !ok {
			return Scan{Reason: "forged"}, nil
		}
		if read.dateID != dateID {
			return Scan{Reason: "wrong_date"}, nil
		}
		row, err := s.queries.CheckIn(ctx, doordb.CheckInParams{
			StaffID: staff.UserID, TicketID: read.ticketID, DateID: dateID, Version: read.version, Late: late, Override: in.Override,
		})
		if err == nil {
			return admitted(row.ID, row.Code, row.Name, row.AvatarUrl, row.TierName, row.DoorAddOns)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Scan{}, err
		}
		ticketID = &read.ticketID
		return s.explain(ctx, staff, dateID, ticketID, nil, &read.version)
	case in.Code != "":
		typed := strings.ToUpper(strings.TrimSpace(in.Code))
		if len(typed) != 8 {
			return Scan{Reason: "unknown_ticket"}, nil
		}
		row, err := s.queries.CheckInByCode(ctx, doordb.CheckInByCodeParams{
			StaffID: staff.UserID, Code: typed, DateID: dateID, Late: late, Override: in.Override,
		})
		if err == nil {
			return admitted(row.ID, row.Code, row.Name, row.AvatarUrl, row.TierName, row.DoorAddOns)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Scan{}, err
		}
		code = &typed
		return s.explain(ctx, staff, dateID, nil, code, nil)
	}
	return Scan{}, apierr.BadRequest("VALIDATION_FAILED", "Send the scanned barcode or the typed code.")
}

func (s *Service) explain(ctx context.Context, staff auth.Principal, dateID string, ticketID, code *string, version *int32) (Scan, error) {
	row, err := s.queries.ExplainScan(ctx, doordb.ExplainScanParams{StaffID: staff.UserID, TicketID: ticketID, Code: code})
	if errors.Is(err, pgx.ErrNoRows) {
		return Scan{Reason: "unknown_ticket"}, nil
	}
	if err != nil {
		return Scan{}, err
	}
	if row.Allowed == nil || !*row.Allowed {
		if code != nil {
			// A typed code from another event reads as unknown, so codes
			// can't be tried out at one door to find valid ones elsewhere.
			return Scan{Reason: "unknown_ticket"}, nil
		}
		return Scan{}, errNotStaff
	}
	early, late := events.Minutes(row.DoorOpensMinutes), staysOpen()
	now := s.now()
	result := Scan{Name: row.Name}
	switch {
	case row.DateID != dateID:
		result.Reason = "wrong_date"
	case row.Status == "used":
		result.Reason, result.UsedAt, result.UsedBy = "already_in", row.UsedAt, row.UsedByName
	case row.Status != "valid":
		result.Reason = "not_valid"
	case row.DateStatus != "scheduled":
		result.Reason = "date_cancelled"
	case version != nil && *version != row.BarcodeVersion:
		result.Reason = "old_barcode"
	case now.Before(row.StartsAt.Add(-early)):
		result.Reason = "too_early"
	case now.After(row.EndsAt.Add(late)):
		result.Reason = "too_late"
	case row.DistanceM > row.GeofenceRadiusM:
		result.Reason, result.DistanceM = "away", &row.DistanceM
	default:
		// It became valid between the two reads; scanning again will work.
		result.Reason = "try_again"
	}
	return result, nil
}

// ---- the holder's location ----

type LocationInput struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	AccuracyM float64 `json:"accuracyM"`
}

var errNoLocation = apierr.NotFound("That ticket isn't yours, or its door isn't open soon.")

// ReportLocation keeps where the holder's phone is while their ticket is
// open, so the door can tell they're at the venue. Only the latest point is
// kept, and only near the event's time.
func (s *Service) ReportLocation(ctx context.Context, holder auth.Principal, ticketID string, in LocationInput) error {
	if in.Latitude < -90 || in.Latitude > 90 || in.Longitude < -180 || in.Longitude > 180 || (in.Latitude == 0 && in.Longitude == 0) {
		return apierr.BadRequest("VALIDATION_FAILED", "That location doesn't look right.")
	}
	accuracy := int32(min(max(in.AccuracyM, 0), 5000))
	n, err := s.queries.ReportTicketLocation(ctx, doordb.ReportTicketLocationParams{
		Latitude: in.Latitude, Longitude: in.Longitude, AccuracyM: accuracy,
		TicketID: ticketID, HolderID: holder.UserID, Late: staysOpen(),
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return errNoLocation
	}
	return nil
}

// ---- offline ----

type RosterTicket struct {
	ID       string     `json:"id"`
	Code     string     `json:"code"`
	Version  int32      `json:"version"`
	Status   string     `json:"status"`
	UsedAt   *time.Time `json:"usedAt"`
	Name     string     `json:"name"`
	TierName string     `json:"tierName"`
}

// Roster is what a door phone needs to check people in with no network:
// the key that proves barcodes are genuine, the door window, and every
// ticket for the date (or those changed since the phone's last sync).
type Roster struct {
	EventID   string    `json:"eventId"`
	EventName string    `json:"eventName"`
	DateID    string    `json:"dateId"`
	StartsAt  time.Time `json:"startsAt"`
	EndsAt    time.Time `json:"endsAt"`
	DoorOpens time.Time `json:"doorOpens"`
	DoorShuts time.Time `json:"doorShuts"`
	// VerificationKey is Vera's ticket public key (Ed25519, base64). A
	// barcode is "<payload>.<signature>" in base64url; the payload is a
	// format byte (1), the ticket id (16 bytes), the date id (16 bytes) and
	// the barcode version (4 bytes, big-endian).
	VerificationKey string         `json:"verificationKey"`
	Tickets         []RosterTicket `json:"tickets"`
	// Since is what to send as since on the next sync.
	Since     time.Time `json:"since"`
	Full      bool      `json:"full"`
	Total     int32     `json:"ticketCount"`
	CheckedIn int32     `json:"checkedIn"`
}

func (s *Service) access(ctx context.Context, user auth.Principal, eventID, dateID string) (doordb.DoorAccessRow, error) {
	row, err := s.queries.DoorAccess(ctx, doordb.DoorAccessParams{EventID: eventID, DateID: dateID, UserID: user.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, errNotFound
	}
	if err != nil {
		return row, err
	}
	if row.Allowed == nil || !*row.Allowed {
		return row, errNotStaff
	}
	return row, nil
}

// DateRoster downloads a date's tickets for offline check-in.
func (s *Service) DateRoster(ctx context.Context, user auth.Principal, eventID, dateID string, since *time.Time) (Roster, error) {
	date, err := s.access(ctx, user, eventID, dateID)
	if err != nil {
		return Roster{}, err
	}
	requested := s.now()
	rows, err := s.queries.Roster(ctx, doordb.RosterParams{DateID: dateID, Since: since})
	if err != nil {
		return Roster{}, err
	}
	counts, err := s.queries.DoorCounts(ctx, dateID)
	if err != nil {
		return Roster{}, err
	}
	early, late := events.Minutes(date.DoorOpensMinutes), staysOpen()
	roster := Roster{
		EventID: date.EventID, EventName: date.EventName, DateID: date.DateID, StartsAt: date.StartsAt, EndsAt: date.EndsAt,
		DoorOpens: date.StartsAt.Add(-early), DoorShuts: date.EndsAt.Add(late),
		VerificationKey: base64.StdEncoding.EncodeToString(s.publicKey), Tickets: make([]RosterTicket, 0, len(rows)),
		Full: since == nil, Total: counts.Tickets, CheckedIn: counts.CheckedIn, Since: requested.Add(-syncOverlap),
	}
	for _, row := range rows {
		roster.Tickets = append(roster.Tickets, RosterTicket{ID: row.ID, Code: row.Code, Version: row.BarcodeVersion, Status: row.Status,
			UsedAt: row.UsedAt, Name: shortName(row.Name), TierName: row.TierName})
	}
	return roster, nil
}

// shortName is what the door sees: a first name and an initial.
func shortName(full string) string {
	parts := strings.Fields(full)
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	last := []rune(parts[len(parts)-1])
	return parts[0] + " " + string(last[0]) + "."
}

type UploadedScan struct {
	ClientScanID string `json:"clientScanId"`
	Barcode      string `json:"barcode"`
	// Code is a ticket's code typed in at the door, for a scan with no barcode.
	Code      string    `json:"code"`
	ScannedAt time.Time `json:"scannedAt"`
}

type ScanResult struct {
	ClientScanID string  `json:"clientScanId"`
	TicketID     *string `json:"ticketId"`
	Outcome      string  `json:"outcome"` // admitted, duplicate or rejected
	Reason       string  `json:"reason,omitempty"`
}

type scanRow struct {
	ClientScanID string `json:"client_scan_id"`
	// A barcode names its ticket and version; a typed code is looked up.
	TicketID  *string   `json:"ticket_id,omitempty"`
	Version   *int32    `json:"version,omitempty"`
	Code      string    `json:"code,omitempty"`
	ScannedAt time.Time `json:"scanned_at"`
}

// Upload records what a phone scanned while offline. Two queries for the
// whole batch. Sending the same batch again (after a dropped connection, a
// crash, an app restart) changes nothing: each scan's id is remembered.
func (s *Service) Upload(ctx context.Context, user auth.Principal, eventID, dateID, deviceID string, scans []UploadedScan) ([]ScanResult, error) {
	if len(scans) == 0 {
		return []ScanResult{}, nil
	}
	if len(scans) > maxBatch {
		return nil, apierr.BadRequest("VALIDATION_FAILED", "Upload up to 500 scans at a time.")
	}
	now := s.now()
	rows := make([]scanRow, 0, len(scans))
	results := []ScanResult{}
	seen := map[string]bool{}
	for _, scan := range scans {
		id := strings.TrimSpace(scan.ClientScanID)
		if id == "" || len(id) > 64 || seen[id] {
			return nil, apierr.BadRequest("VALIDATION_FAILED", "Each scan needs its own id (up to 64 characters).")
		}
		seen[id] = true
		if scan.ScannedAt.After(now.Add(clockSkew)) {
			return nil, apierr.BadRequest("VALIDATION_FAILED", "A scan's time is in the future. Check the phone's clock.")
		}
		if typed := strings.ToUpper(strings.TrimSpace(scan.Code)); scan.Barcode == "" && typed != "" {
			if len(typed) > 40 {
				return nil, apierr.BadRequest("VALIDATION_FAILED", "A typed code is up to 40 characters.")
			}
			rows = append(rows, scanRow{ClientScanID: id, Code: typed, ScannedAt: scan.ScannedAt})
			continue
		}
		read, ok := s.readBarcode(scan.Barcode)
		if !ok || read.dateID != dateID {
			// Forged, or another date's: recorded as rejected with no ticket.
			reason := "forged"
			if ok {
				reason = "wrong_date"
			}
			results = append(results, ScanResult{ClientScanID: id, Outcome: "rejected", Reason: reason})
			continue
		}
		ticket := read.ticketID
		version := read.version
		rows = append(rows, scanRow{ClientScanID: id, TicketID: &ticket, Version: &version, ScannedAt: scan.ScannedAt})
	}

	if _, err := s.queries.UseDevice(ctx, doordb.UseDeviceParams{DeviceID: deviceID, EventID: eventID, UserID: user.UserID}); errors.Is(err, pgx.ErrNoRows) {
		return nil, apierr.Forbidden("This phone isn't registered for this event's door, or was switched off.")
	} else if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return results, nil
	}
	encoded, _ := json.Marshal(rows) // plain structs; can't fail
	applied, err := s.queries.ApplyScans(ctx, doordb.ApplyScansParams{
		Scans: encoded, DeviceID: deviceID, UserID: user.UserID, DateID: dateID, EventID: eventID, Late: staysOpen(),
	})
	if err != nil {
		return nil, err
	}
	for _, row := range applied {
		results = append(results, ScanResult{ClientScanID: row.ClientScanID, TicketID: row.TicketID, Outcome: row.Outcome, Reason: row.Reason})
	}
	return results, nil
}

// ---- devices ----

type Device struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	UserID     string     `json:"userId,omitempty"`
	UserName   string     `json:"userName,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastSeenAt *time.Time `json:"lastSeenAt,omitempty"`
	RevokedAt  *time.Time `json:"revokedAt"`
	Admitted   int32      `json:"admitted"`
}

func (s *Service) RegisterDevice(ctx context.Context, user auth.Principal, eventID, name string) (Device, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 60 {
		return Device{}, apierr.BadRequest("VALIDATION_FAILED", "Name the phone in 1 to 60 characters.")
	}
	if _, err := s.eventAccess(ctx, user, eventID); err != nil {
		return Device{}, err
	}
	row, err := s.queries.RegisterDevice(ctx, doordb.RegisterDeviceParams{EventID: eventID, UserID: user.UserID, Name: name})
	if err != nil {
		return Device{}, err
	}
	return Device{ID: row.ID, Name: row.Name, CreatedAt: row.CreatedAt, UserID: user.UserID}, nil
}

// eventAccess checks door access to an event through any of its dates.
func (s *Service) eventAccess(ctx context.Context, user auth.Principal, eventID string) (bool, error) {
	var allowed bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events e WHERE e.id = $1 AND (e.organizer_id = $2
		OR EXISTS (SELECT 1 FROM event_staff s WHERE s.event_id = e.id AND s.user_id = $2)))`, eventID, user.UserID).Scan(&allowed)
	if err != nil {
		return false, err
	}
	if !allowed {
		return false, errNotStaff
	}
	return true, nil
}

func (s *Service) Devices(ctx context.Context, user auth.Principal, eventID string) ([]Device, error) {
	if _, err := s.eventAccess(ctx, user, eventID); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListDevices(ctx, eventID)
	if err != nil {
		return nil, err
	}
	devices := make([]Device, 0, len(rows))
	for _, row := range rows {
		seen := row.LastSeenAt
		devices = append(devices, Device{ID: row.ID, Name: row.Name, UserID: row.UserID, UserName: row.UserName, CreatedAt: row.CreatedAt,
			LastSeenAt: &seen, RevokedAt: row.RevokedAt, Admitted: row.Admitted})
	}
	return devices, nil
}

func (s *Service) RevokeDevice(ctx context.Context, user auth.Principal, eventID, deviceID string) error {
	revoked, err := s.queries.RevokeDevice(ctx, doordb.RevokeDeviceParams{DeviceID: deviceID, EventID: eventID, UserID: user.UserID})
	if err != nil {
		return err
	}
	if revoked == 0 {
		return apierr.New(404, "DEVICE_NOT_FOUND", "That phone isn't one you can switch off.")
	}
	return nil
}

type Conflict struct {
	ClientScanID string     `json:"clientScanId"`
	ScannedAt    time.Time  `json:"scannedAt"`
	ReceivedAt   time.Time  `json:"receivedAt"`
	Outcome      string     `json:"outcome"`
	Reason       string     `json:"reason"`
	DeviceName   string     `json:"deviceName"`
	Code         *string    `json:"code"`
	Name         string     `json:"name"`
	UsedAt       *time.Time `json:"usedAt"`
}

// Conflicts lists offline scans that didn't let anyone in, for the
// organizer to look over after the night.
func (s *Service) Conflicts(ctx context.Context, user auth.Principal, eventID, dateID string) ([]Conflict, error) {
	if _, err := s.access(ctx, user, eventID, dateID); err != nil {
		return nil, err
	}
	rows, err := s.queries.DoorConflicts(ctx, dateID)
	if err != nil {
		return nil, err
	}
	conflicts := make([]Conflict, 0, len(rows))
	for _, row := range rows {
		conflicts = append(conflicts, Conflict{ClientScanID: row.ClientScanID, ScannedAt: row.ScannedAt, ReceivedAt: row.ReceivedAt,
			Outcome: row.Outcome, Reason: row.Reason, DeviceName: row.DeviceName, Code: row.Code, Name: shortName(row.Name), UsedAt: row.UsedAt})
	}
	return conflicts, nil
}
