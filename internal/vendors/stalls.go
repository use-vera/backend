package vendors

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/vendors/vendorsdb"
)

const maxStallTypes = 12

// ---- The stall plan ----

type StallType struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	FeeKobo    int64  `json:"feeKobo"`
	VeraFee    int64  `json:"veraFeeKobo"`
	VendorPays int64  `json:"vendorPaysKobo"`
	Quantity   int32  `json:"quantity"`
	Taken      int32  `json:"taken"`
	Left       int32  `json:"left"`
	Confirmed  int32  `json:"confirmed"`
	InProgress int32  `json:"inProgress"`
	Includes   string `json:"includes"`
	SortOrder  int32  `json:"sortOrder"`
}

type StallPlan struct {
	// Planned is false until the organiser saves a plan.
	Planned         bool        `json:"planned"`
	AcceptsRequests bool        `json:"acceptsRequests"`
	PayBy           *time.Time  `json:"payBy"`
	EventStartsAt   time.Time   `json:"eventStartsAt"`
	Types           []StallType `json:"types"`
}

func (s *Service) ownEvent(ctx context.Context, organizer auth.Principal, eventID string) (vendorsdb.EventForStallsRow, error) {
	event, err := s.queries.EventForStalls(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return event, errEventNotFound
	}
	if err != nil {
		return event, err
	}
	if event.OrganizerID != organizer.UserID {
		return event, errEventNotFound
	}
	return event, nil
}

// Plan is an event's stall plan, for its organiser.
func (s *Service) Plan(ctx context.Context, organizer auth.Principal, eventID string) (StallPlan, error) {
	event, err := s.ownEvent(ctx, organizer, eventID)
	if err != nil {
		return StallPlan{}, err
	}
	return s.plan(ctx, event)
}

func (s *Service) plan(ctx context.Context, event vendorsdb.EventForStallsRow) (StallPlan, error) {
	out := StallPlan{EventStartsAt: event.FirstStartsAt, Types: []StallType{}}
	plan, err := s.queries.GetStallPlan(ctx, event.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if err == nil {
		out.Planned, out.AcceptsRequests, out.PayBy = true, plan.AcceptsRequests, &plan.PayBy
	}
	types, err := s.queries.StallTypes(ctx, event.ID)
	if err != nil {
		return out, err
	}
	for _, t := range types {
		out.Types = append(out.Types, StallType{ID: t.ID, Name: t.Name, Category: t.Category, FeeKobo: t.FeeKobo, VeraFee: VeraFee(t.FeeKobo),
			VendorPays: t.FeeKobo + VeraFee(t.FeeKobo), Quantity: t.Quantity, Taken: t.Taken, Left: max(t.Quantity-t.Taken, 0),
			Confirmed: t.Confirmed, InProgress: t.InProgress, Includes: t.Includes, SortOrder: t.SortOrder})
	}
	return out, nil
}

type StallTypeInput struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
	FeeKobo  int64  `json:"feeKobo"`
	Quantity int32  `json:"quantity"`
	Includes string `json:"includes"`
}

type PlanInput struct {
	AcceptsRequests bool             `json:"acceptsRequests"`
	PayBy           time.Time        `json:"payBy"`
	Types           []StallTypeInput `json:"types"`
}

// SavePlan saves an event's stall plan. Types sent with an id change;
// without one they're added; ones left out are removed, unless a vendor is
// already invited to, asking for, or holding one.
func (s *Service) SavePlan(ctx context.Context, organizer auth.Principal, eventID string, in PlanInput) (StallPlan, error) {
	event, err := s.ownEvent(ctx, organizer, eventID)
	if err != nil {
		return StallPlan{}, err
	}
	if event.Status == "cancelled" {
		return StallPlan{}, apierr.Conflict("EVENT_CANCELLED", "This event has been called off.")
	}
	now := s.now()
	if !event.FirstStartsAt.After(now) {
		return StallPlan{}, errEventStarted
	}
	if !in.PayBy.After(now) || !in.PayBy.Before(event.FirstStartsAt) {
		return StallPlan{}, invalid("payBy", "Vendors need to pay after today and before the event starts.")
	}
	if len(in.Types) < 1 || len(in.Types) > maxStallTypes {
		return StallPlan{}, invalid("types", fmt.Sprintf("Offer one to %d kinds of stall.", maxStallTypes))
	}
	current, err := s.queries.StallTypes(ctx, eventID)
	if err != nil {
		return StallPlan{}, err
	}
	known := map[string]vendorsdb.StallTypesRow{}
	for _, t := range current {
		known[t.ID] = t
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return StallPlan{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if err := queries.UpsertStallPlan(ctx, vendorsdb.UpsertStallPlanParams{EventID: eventID, AcceptsRequests: in.AcceptsRequests, PayBy: in.PayBy.UTC()}); err != nil {
		return StallPlan{}, err
	}
	kept := map[string]bool{}
	for i, t := range in.Types {
		name, err := cleanText(t.Name, 2, 60, "types")
		if err != nil {
			return StallPlan{}, err
		}
		includes, err := cleanText(t.Includes, 0, 300, "types")
		if err != nil {
			return StallPlan{}, err
		}
		if !slices.Contains(Categories, t.Category) {
			return StallPlan{}, invalid("types", "A stall's category is food, drinks, fashion, art, beauty, services or other.")
		}
		if t.FeeKobo != 0 && (t.FeeKobo < 10_000 || t.FeeKobo > 1_000_000_000) {
			return StallPlan{}, invalid("types", "A stall fee is free, or from ₦100 to ₦10,000,000.")
		}
		if t.Quantity < 1 || t.Quantity > 500 {
			return StallPlan{}, invalid("types", "Offer 1 to 500 stalls of each kind.")
		}
		order := int32(i) // #nosec G115 -- at most 12 types
		if t.ID == "" {
			if err := queries.InsertStallType(ctx, vendorsdb.InsertStallTypeParams{EventID: eventID, Name: name, Category: t.Category,
				FeeKobo: t.FeeKobo, Quantity: t.Quantity, Includes: includes, SortOrder: order}); err != nil {
				return StallPlan{}, err
			}
			continue
		}
		existing, ok := known[t.ID]
		if !ok {
			return StallPlan{}, errStallTypeGone
		}
		if t.Quantity < existing.Taken {
			return StallPlan{}, invalid("types", fmt.Sprintf("%s already has %d stalls taken; offer at least that many.", existing.Name, existing.Taken))
		}
		// A fee can't change under a vendor who's been asked to pay it.
		if t.FeeKobo != existing.FeeKobo && (existing.InProgress > 0 || existing.Confirmed > 0) {
			return StallPlan{}, apierr.Conflict("FEE_LOCKED", fmt.Sprintf("Vendors are already invited to or holding %s stalls, so its fee can't change. Add a new kind of stall instead.", existing.Name))
		}
		if _, err := queries.UpdateStallType(ctx, vendorsdb.UpdateStallTypeParams{ID: t.ID, EventID: eventID, Name: name, Category: t.Category,
			FeeKobo: t.FeeKobo, Quantity: t.Quantity, Includes: includes, SortOrder: order}); err != nil {
			return StallPlan{}, err
		}
		kept[t.ID] = true
	}
	for id, t := range known {
		if kept[id] {
			continue
		}
		if t.InProgress > 0 || t.Confirmed > 0 {
			return StallPlan{}, apierr.Conflict("STALL_TYPE_IN_USE", fmt.Sprintf("Vendors are already invited to or holding %s stalls, so it can't be removed.", t.Name))
		}
		if err := queries.ArchiveStallType(ctx, vendorsdb.ArchiveStallTypeParams{ID: id, EventID: eventID}); err != nil {
			return StallPlan{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return StallPlan{}, err
	}
	return s.plan(ctx, event)
}

// ---- Stalls: a vendor at an event ----

type StallVendor struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	LogoURL    string   `json:"logoUrl"`
	City       string   `json:"city"`
	Categories []string `json:"categories"`
}

type StallEvent struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	ImageURL string    `json:"imageUrl"`
	StartsAt time.Time `json:"startsAt"`
	Status   string    `json:"status,omitempty"`
}

type StallTypeSummary struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category,omitempty"`
	Includes string `json:"includes,omitempty"`
}

type StallPrice struct {
	FeeKobo     int64 `json:"feeKobo"`
	VeraFeeKobo int64 `json:"veraFeeKobo"`
	TotalKobo   int64 `json:"totalKobo"`
}

type StallPayment struct {
	ID               string     `json:"id"`
	Status           string     `json:"status"`
	AmountKobo       int64      `json:"amountKobo"`
	Reference        string     `json:"reference"`
	AuthorizationURL *string    `json:"authorizationUrl"`
	RefundKobo       int64      `json:"refundKobo"`
	PaidAt           *time.Time `json:"paidAt"`
	HoldExpiresAt    time.Time  `json:"holdExpiresAt"`
}

// Stall is a vendor at an event: where things stand, and what the caller
// can do next (youCan), so screens only offer what will work.
type Stall struct {
	ID           string           `json:"id"`
	Status       string           `json:"status"`
	Origin       string           `json:"origin"`
	Note         string           `json:"note"`
	ClosedReason string           `json:"closedReason"`
	PayBy        time.Time        `json:"payBy"`
	CreatedAt    time.Time        `json:"createdAt"`
	RespondedAt  *time.Time       `json:"respondedAt"`
	ConfirmedAt  *time.Time       `json:"confirmedAt"`
	ClosedAt     *time.Time       `json:"closedAt"`
	Vendor       StallVendor      `json:"vendor"`
	Event        StallEvent       `json:"event"`
	StallType    StallTypeSummary `json:"stallType"`
	Price        StallPrice       `json:"price"`
	Payment      *StallPayment    `json:"payment"`
	// Role is "organizer" or "vendor": who's looking.
	Role   string   `json:"role"`
	YouCan []string `json:"youCan"`
}

func price(fee int64) StallPrice {
	return StallPrice{FeeKobo: fee, VeraFeeKobo: VeraFee(fee), TotalKobo: fee + VeraFee(fee)}
}

// stallFor loads a stall for one of its two sides; anyone else gets a 404.
func (s *Service) stallFor(ctx context.Context, caller auth.Principal, stallID string) (vendorsdb.GetStallRow, string, error) {
	row, err := s.queries.GetStall(ctx, stallID)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, "", errStallNotFound
	}
	if err != nil {
		return row, "", err
	}
	switch caller.UserID {
	case row.OrganizerID:
		return row, "organizer", nil
	case row.VendorOwnerID:
		return row, "vendor", nil
	}
	return row, "", errStallNotFound
}

func actions(row vendorsdb.GetStallRow, role string, now time.Time) []string {
	open := now.Before(row.PayBy)
	started := !now.Before(row.EventStartsAt)
	out := []string{}
	switch role {
	case "vendor":
		switch row.Status {
		case "invited":
			if open {
				out = append(out, "accept")
			}
			out = append(out, "decline")
		case "requested":
			out = append(out, "withdraw")
		case "awaiting_payment":
			if open && row.FeeKobo > 0 {
				out = append(out, "pay")
			}
			out = append(out, "withdraw")
		case "confirmed":
			if !started {
				out = append(out, "withdraw")
			}
		}
	case "organizer":
		switch row.Status {
		case "requested":
			if open {
				out = append(out, "approve")
			}
			out = append(out, "decline")
		case "invited", "awaiting_payment":
			out = append(out, "cancel")
		case "confirmed":
			if !started {
				out = append(out, "remove")
			}
		}
	}
	return out
}

func (s *Service) present(ctx context.Context, row vendorsdb.GetStallRow, role string) (Stall, error) {
	st := Stall{ID: row.ID, Status: row.Status, Origin: row.Origin, Note: row.Note, ClosedReason: row.ClosedReason, PayBy: row.PayBy,
		CreatedAt: row.CreatedAt, RespondedAt: row.RespondedAt, ConfirmedAt: row.ConfirmedAt, ClosedAt: row.ClosedAt,
		Vendor:    StallVendor{ID: row.VendorID, Name: row.VendorName, LogoURL: row.VendorLogoUrl, City: row.VendorCity, Categories: row.VendorCategories},
		Event:     StallEvent{ID: row.EventID, Name: row.EventName, ImageURL: row.EventImageUrl, StartsAt: row.EventStartsAt, Status: row.EventStatus},
		StallType: StallTypeSummary{ID: row.StallTypeID, Name: row.StallTypeName, Category: row.StallCategory, Includes: row.StallIncludes},
		Price:     price(row.FeeKobo), Role: role, YouCan: actions(row, role, s.now())}
	payment, err := s.queries.LatestStallPayment(ctx, row.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return st, err
	}
	if err == nil {
		st.Payment = &StallPayment{ID: payment.ID, Status: payment.Status, AmountKobo: payment.AmountKobo, Reference: payment.PaymentReference,
			AuthorizationURL: payment.AuthorizationUrl,
			RefundKobo:       payment.RefundKobo, PaidAt: payment.PaidAt, HoldExpiresAt: payment.ExpiresAt}
		// A refund settles at the agreed price, which may differ from today's.
		st.Price = StallPrice{FeeKobo: payment.FeeKobo, VeraFeeKobo: payment.VeraFeeKobo, TotalKobo: payment.AmountKobo}
	}
	return st, nil
}

// Get is one stall, for either side.
func (s *Service) Get(ctx context.Context, caller auth.Principal, stallID string) (Stall, error) {
	row, role, err := s.stallFor(ctx, caller, stallID)
	if err != nil {
		return Stall{}, err
	}
	return s.present(ctx, row, role)
}

type InviteInput struct {
	VendorID    string `json:"vendorId"`
	StallTypeID string `json:"stallTypeId"`
	Note        string `json:"note"`
}

func explainOpen(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return errAlreadyTalking
	}
	return err
}

// Invite asks a vendor to take a stall at the organiser's event.
func (s *Service) Invite(ctx context.Context, organizer auth.Principal, eventID string, in InviteInput) (Stall, error) {
	event, err := s.ownEvent(ctx, organizer, eventID)
	if err != nil {
		return Stall{}, err
	}
	if event.Status != "published" {
		return Stall{}, errEventNotLive
	}
	plan, err := s.queries.GetStallPlan(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Stall{}, errNoPlan
	}
	if err != nil {
		return Stall{}, err
	}
	if !plan.PayBy.After(s.now()) {
		return Stall{}, errPayByPassed
	}
	stallType, err := s.queries.GetStallType(ctx, vendorsdb.GetStallTypeParams{ID: in.StallTypeID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Stall{}, errStallTypeGone
	}
	if err != nil {
		return Stall{}, err
	}
	if stallType.Taken >= stallType.Quantity {
		return Stall{}, errTypeFull
	}
	vendor, err := s.queries.VendorProfile(ctx, vendorsdb.VendorProfileParams{ViewerID: organizer.UserID, ID: in.VendorID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Stall{}, errVendorNotFound
	}
	if err != nil {
		return Stall{}, err
	}
	if vendor.OwnerID == organizer.UserID {
		return Stall{}, errOwnEvent
	}
	note, err := cleanText(in.Note, 0, 600, "note")
	if err != nil {
		return Stall{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Stall{}, err
	}
	defer tx.Rollback(ctx)
	id, err := s.queries.WithTx(tx).CreateStall(ctx, vendorsdb.CreateStallParams{EventID: eventID, VendorID: vendor.ID, StallTypeID: stallType.ID,
		Origin: "invite", Status: "invited", Note: note, PayBy: plan.PayBy})
	if err != nil {
		return Stall{}, explainOpen(err)
	}
	if _, err := s.notifier.Send(ctx, tx, notify.Notification{
		UserID: vendor.OwnerID, ActorID: organizer.UserID, Kind: notify.KindStallInvite, EventID: eventID,
		Title: "You're invited to sell at " + event.Name, Body: stallType.Name + ". Accept and pay by " + lagosDay(plan.PayBy) + ".",
		Data: map[string]string{"stallId": id, "eventId": eventID},
	}); err != nil {
		return Stall{}, err
	}
	email, err := s.ownerEmail(ctx, vendor.OwnerID)
	if err != nil {
		return Stall{}, err
	}
	cost := "It's a free stall."
	if stallType.FeeKobo > 0 {
		cost = "It costs " + mail.Naira(stallType.FeeKobo+VeraFee(stallType.FeeKobo)) + ", including Vera's fee."
	}
	if err := s.emails.EnqueueEmail(ctx, tx, mail.StallInvitation(email, event.Name, stallType.Name, cost, note, lagosDay(plan.PayBy))); err != nil {
		return Stall{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Stall{}, err
	}
	return s.Get(ctx, organizer, id)
}

type RequestInput struct {
	StallTypeID string `json:"stallTypeId"`
	Pitch       string `json:"pitch"`
}

// Request is a vendor asking for a stall at an event that takes requests.
func (s *Service) Request(ctx context.Context, owner auth.Principal, eventID string, in RequestInput) (Stall, error) {
	vendor, err := s.myVendor(ctx, owner)
	if err != nil {
		return Stall{}, err
	}
	event, err := s.queries.EventForStalls(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Stall{}, errEventNotFound
	}
	if err != nil {
		return Stall{}, err
	}
	if event.Status != "published" {
		return Stall{}, errEventNotFound
	}
	if event.OrganizerID == owner.UserID {
		return Stall{}, errOwnEvent
	}
	plan, err := s.queries.GetStallPlan(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !plan.AcceptsRequests) {
		return Stall{}, errRequestsClosed
	}
	if err != nil {
		return Stall{}, err
	}
	if !plan.PayBy.After(s.now()) {
		return Stall{}, errPayByPassed
	}
	stallType, err := s.queries.GetStallType(ctx, vendorsdb.GetStallTypeParams{ID: in.StallTypeID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Stall{}, errStallTypeGone
	}
	if err != nil {
		return Stall{}, err
	}
	if stallType.Taken >= stallType.Quantity {
		return Stall{}, errTypeFull
	}
	pitch, err := cleanText(in.Pitch, 0, 600, "pitch")
	if err != nil {
		return Stall{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Stall{}, err
	}
	defer tx.Rollback(ctx)
	id, err := s.queries.WithTx(tx).CreateStall(ctx, vendorsdb.CreateStallParams{EventID: eventID, VendorID: vendor.ID, StallTypeID: stallType.ID,
		Origin: "request", Status: "requested", Note: pitch, PayBy: plan.PayBy})
	if err != nil {
		return Stall{}, explainOpen(err)
	}
	if _, err := s.notifier.Send(ctx, tx, notify.Notification{
		UserID: event.OrganizerID, ActorID: owner.UserID, Kind: notify.KindStallRequest, EventID: eventID,
		Title: vendor.Name + " would like a stall at " + event.Name, Body: "They're asking for a " + stallType.Name + " stall.",
		Data: map[string]string{"stallId": id, "eventId": eventID},
	}); err != nil {
		return Stall{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Stall{}, err
	}
	return s.Get(ctx, owner, id)
}

// ActionInput carries what an action may need: a reason when declining,
// cancelling or removing; a different stall type when approving.
type ActionInput struct {
	Reason      string `json:"reason"`
	StallTypeID string `json:"stallTypeId"`
}

// Act moves a stall on. Which actions exist depends on who's asking and
// the stage (see actions); anything else is refused.
func (s *Service) Act(ctx context.Context, caller auth.Principal, stallID, action string, in ActionInput) (Stall, error) {
	row, role, err := s.stallFor(ctx, caller, stallID)
	if err != nil {
		return Stall{}, err
	}
	if !slices.Contains(actions(row, role, s.now()), action) {
		switch {
		case (action == "accept" || action == "approve" || action == "pay") && !s.now().Before(row.PayBy):
			return Stall{}, errPayByPassed
		case (action == "withdraw" || action == "remove") && row.Status == "confirmed":
			return Stall{}, errEventStarted
		}
		return Stall{}, errWrongStage
	}
	reason, err := cleanText(in.Reason, 0, 300, "reason")
	if err != nil {
		return Stall{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Stall{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if _, err := queries.LockStall(ctx, stallID); err != nil {
		return Stall{}, err
	}
	move := func(to string, from ...string) error {
		_, err := queries.MoveStall(ctx, vendorsdb.MoveStallParams{ID: stallID, Status: to, FromStatuses: from, ClosedReason: reason})
		if errors.Is(err, pgx.ErrNoRows) {
			return errWrongStage
		}
		return err
	}
	var tell *notify.Notification
	update := func(to, title, body string) {
		tell = &notify.Notification{UserID: to, ActorID: caller.UserID, Kind: notify.KindStallUpdate, EventID: row.EventID,
			Title: title, Body: body, Data: map[string]string{"stallId": stallID, "eventId": row.EventID}}
	}

	switch action {
	case "accept", "approve":
		typeID := row.StallTypeID
		if action == "approve" && in.StallTypeID != "" && in.StallTypeID != row.StallTypeID {
			stallType, err := queries.GetStallType(ctx, vendorsdb.GetStallTypeParams{ID: in.StallTypeID, EventID: row.EventID})
			if errors.Is(err, pgx.ErrNoRows) {
				return Stall{}, errStallTypeGone
			}
			if err != nil {
				return Stall{}, err
			}
			typeID, row.FeeKobo = stallType.ID, stallType.FeeKobo
		}
		from := "invited"
		if action == "approve" {
			from = "requested"
		}
		to := "awaiting_payment"
		if row.FeeKobo == 0 {
			// A free stall is theirs once both sides agree, if one is left.
			if err := takeOne(ctx, queries, typeID); err != nil {
				return Stall{}, err
			}
			to = "confirmed"
		}
		if _, err := queries.MoveStall(ctx, vendorsdb.MoveStallParams{ID: stallID, Status: to, FromStatuses: []string{from}, StallTypeID: &typeID}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return Stall{}, errWrongStage
			}
			return Stall{}, err
		}
		if action == "accept" {
			body := "They'll pay the stall fee next."
			if to == "confirmed" {
				body = "Their stall is confirmed."
			}
			update(row.OrganizerID, row.VendorName+" accepted your invitation", body)
		} else {
			body := fmt.Sprintf("Pay %s by %s to confirm it.", naira(row.FeeKobo+VeraFee(row.FeeKobo)), lagosDay(row.PayBy))
			if to == "confirmed" {
				body = "Your stall is confirmed."
			}
			update(row.VendorOwnerID, row.EventName+" accepted your request", body)
		}
	case "decline":
		if role == "vendor" {
			if err := move("declined", "invited"); err != nil {
				return Stall{}, err
			}
			update(row.OrganizerID, row.VendorName+" declined your invitation", orElse(reason, "The "+row.StallTypeName+" stall at "+row.EventName+" is still open."))
		} else {
			if err := move("declined", "requested"); err != nil {
				return Stall{}, err
			}
			update(row.VendorOwnerID, row.EventName+" declined your request", orElse(reason, "They didn't give a reason."))
		}
	case "cancel":
		if err := s.dropHold(ctx, queries, stallID); err != nil {
			return Stall{}, err
		}
		if err := move("cancelled", "invited", "awaiting_payment"); err != nil {
			return Stall{}, err
		}
		update(row.VendorOwnerID, row.EventName+" withdrew its invitation", orElse(reason, "They didn't give a reason."))
	case "withdraw":
		if row.Status == "confirmed" {
			if err := s.refundConfirmed(ctx, queries, row, "vendor"); err != nil {
				return Stall{}, err
			}
		} else if err := s.dropHold(ctx, queries, stallID); err != nil {
			return Stall{}, err
		}
		if err := move("withdrawn", "requested", "awaiting_payment", "confirmed"); err != nil {
			return Stall{}, err
		}
		update(row.OrganizerID, row.VendorName+" withdrew from "+row.EventName, orElse(reason, "Their "+row.StallTypeName+" stall is free again."))
	case "remove":
		if err := s.refundConfirmed(ctx, queries, row, "organizer"); err != nil {
			return Stall{}, err
		}
		if err := move("removed", "confirmed"); err != nil {
			return Stall{}, err
		}
		update(row.VendorOwnerID, row.EventName+" removed your stall", "Your stall fee is on its way back to you.")
	case "pay":
		// Paying has its own entry point (Pay); Act only moves stages.
		return Stall{}, errWrongStage
	}
	if tell != nil {
		if _, err := s.notifier.Send(ctx, tx, *tell); err != nil {
			return Stall{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Stall{}, err
	}
	return s.Get(ctx, caller, stallID)
}

// orElse is the reason someone gave, or what to say when they gave none: a
// notification always needs a body.
func orElse(reason, otherwise string) string {
	if reason == "" {
		return otherwise
	}
	return reason
}

// takeOne takes a stall of a type, or says they've all gone.
func takeOne(ctx context.Context, queries *vendorsdb.Queries, stallTypeID string) error {
	if _, err := queries.TakeStall(ctx, stallTypeID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23514" {
			return errTypeFull
		}
		return err
	}
	return nil
}

// dropHold cancels a payment in progress and gives its stall back.
func (s *Service) dropHold(ctx context.Context, queries *vendorsdb.Queries, stallID string) error {
	payment, err := queries.LatestStallPayment(ctx, stallID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if payment.Status != "pending" {
		return nil
	}
	if _, err := queries.CancelStallPayment(ctx, payment.ID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	row, err := queries.LockStall(ctx, stallID)
	if err != nil {
		return err
	}
	return queries.ReleaseStall(ctx, row.StallTypeID)
}

// refundConfirmed gives a confirmed stall back: its place returns to the
// plan, and a paid fee is queued to go back (cause decides how much).
func (s *Service) refundConfirmed(ctx context.Context, queries *vendorsdb.Queries, row vendorsdb.GetStallRow, cause string) error {
	if err := queries.ReleaseStall(ctx, row.StallTypeID); err != nil {
		return err
	}
	payment, err := queries.LockPaidStallPayment(ctx, row.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // a free stall
	}
	if err != nil {
		return err
	}
	if payment.SettledAt != nil {
		return errEventStarted
	}
	return queries.MarkStallPaymentRefundDue(ctx, vendorsdb.MarkStallPaymentRefundDueParams{PaymentID: payment.ID, Cause: cause})
}

// ---- Lists ----

type StallSummary struct {
	ID           string           `json:"id"`
	Status       string           `json:"status"`
	Origin       string           `json:"origin"`
	Note         string           `json:"note"`
	ClosedReason string           `json:"closedReason"`
	PayBy        time.Time        `json:"payBy"`
	CreatedAt    time.Time        `json:"createdAt"`
	ConfirmedAt  *time.Time       `json:"confirmedAt"`
	Vendor       *StallVendor     `json:"vendor,omitempty"`
	Event        *StallEvent      `json:"event,omitempty"`
	StallType    StallTypeSummary `json:"stallType"`
	Price        StallPrice       `json:"price"`
}

// EventStalls is everyone at an event, for its organiser.
func (s *Service) EventStalls(ctx context.Context, organizer auth.Principal, eventID string) ([]StallSummary, error) {
	if _, err := s.ownEvent(ctx, organizer, eventID); err != nil {
		return nil, err
	}
	rows, err := s.queries.EventStalls(ctx, eventID)
	if err != nil {
		return nil, err
	}
	out := make([]StallSummary, 0, len(rows))
	for _, r := range rows {
		out = append(out, StallSummary{ID: r.ID, Status: r.Status, Origin: r.Origin, Note: r.Note, ClosedReason: r.ClosedReason, PayBy: r.PayBy,
			CreatedAt: r.CreatedAt, ConfirmedAt: r.ConfirmedAt,
			Vendor:    &StallVendor{ID: r.VendorID, Name: r.VendorName, LogoURL: r.VendorLogoUrl, City: r.VendorCity, Categories: r.VendorCategories},
			StallType: StallTypeSummary{ID: r.StallTypeID, Name: r.StallTypeName}, Price: price(r.FeeKobo)})
	}
	return out, nil
}

// MyStalls is the caller's invitations, requests and stalls as a vendor.
func (s *Service) MyStalls(ctx context.Context, owner auth.Principal) ([]StallSummary, error) {
	vendor, err := s.myVendor(ctx, owner)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries.VendorStalls(ctx, vendor.ID)
	if err != nil {
		return nil, err
	}
	out := make([]StallSummary, 0, len(rows))
	for _, r := range rows {
		out = append(out, StallSummary{ID: r.ID, Status: r.Status, Origin: r.Origin, Note: r.Note, ClosedReason: r.ClosedReason, PayBy: r.PayBy,
			CreatedAt: r.CreatedAt, ConfirmedAt: r.ConfirmedAt,
			Event:     &StallEvent{ID: r.EventID, Name: r.EventName, ImageURL: r.EventImageUrl, StartsAt: r.EventStartsAt},
			StallType: StallTypeSummary{Name: r.StallTypeName}, Price: price(r.FeeKobo)})
	}
	return out, nil
}

type OpenEvent struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	ImageURL string    `json:"imageUrl"`
	City     string    `json:"city"`
	StartsAt time.Time `json:"startsAt"`
	PayBy    time.Time `json:"payBy"`
}

// OpenEvents lists events taking requests from vendors.
func (s *Service) OpenEvents(ctx context.Context, caller auth.Principal) ([]OpenEvent, error) {
	rows, err := s.queries.EventsOpenToRequests(ctx, caller.UserID)
	if err != nil {
		return nil, err
	}
	out := make([]OpenEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, OpenEvent{ID: r.ID, Name: r.Name, ImageURL: r.ImageUrl, City: r.City, StartsAt: r.StartsAt, PayBy: r.PayBy})
	}
	return out, nil
}

// OfferedStall is a kind of stall as a vendor sees it: what it costs them
// and whether any are left, without the organiser's own numbers.
type OfferedStall struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	FeeKobo    int64  `json:"feeKobo"`
	VeraFee    int64  `json:"veraFeeKobo"`
	VendorPays int64  `json:"vendorPaysKobo"`
	Left       int32  `json:"left"`
	Includes   string `json:"includes"`
}

type OpenEventPage struct {
	Event    OpenEvent      `json:"event"`
	HostName string         `json:"hostName"`
	Stalls   []OfferedStall `json:"stalls"`
	// The caller's stall here if they already have one going, so they're
	// sent to it instead of asking twice.
	StallID *string `json:"stallId"`
}

// OpenEventPage is one event taking requests, for a vendor deciding whether
// to ask for a stall. Events not taking requests are not found.
func (s *Service) OpenEventPage(ctx context.Context, caller auth.Principal, eventID string) (OpenEventPage, error) {
	row, err := s.queries.OpenEventForVendors(ctx, vendorsdb.OpenEventForVendorsParams{ID: eventID, ViewerID: caller.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return OpenEventPage{}, errEventNotFound
	}
	if err != nil {
		return OpenEventPage{}, err
	}
	out := OpenEventPage{
		Event:    OpenEvent{ID: row.ID, Name: row.Name, ImageURL: row.ImageUrl, City: row.City, StartsAt: row.StartsAt, PayBy: row.PayBy},
		HostName: row.HostName,
		Stalls:   []OfferedStall{},
	}
	types, err := s.queries.StallTypes(ctx, eventID)
	if err != nil {
		return out, err
	}
	for _, t := range types {
		out.Stalls = append(out.Stalls, OfferedStall{ID: t.ID, Name: t.Name, Category: t.Category, FeeKobo: t.FeeKobo, VeraFee: VeraFee(t.FeeKobo),
			VendorPays: t.FeeKobo + VeraFee(t.FeeKobo), Left: max(t.Quantity-t.Taken, 0), Includes: t.Includes})
	}
	vendor, err := s.myVendor(ctx, caller)
	if errors.Is(err, errNoVendor) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	stallID, err := s.queries.OpenStallAt(ctx, vendorsdb.OpenStallAtParams{EventID: eventID, VendorID: vendor.ID})
	if err == nil {
		out.StallID = &stallID
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	return out, nil
}

// lagosDay is a pay-by date as people in Lagos read it. Lagos is UTC+1 all
// year, so no timezone data is needed.
func lagosDay(at time.Time) string {
	return at.In(time.FixedZone("Africa/Lagos", 60*60)).Format("2 Jan")
}

func naira(kobo int64) string {
	whole := kobo / 100
	s := fmt.Sprintf("%d", whole)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if rest := kobo % 100; rest != 0 {
		return fmt.Sprintf("₦%s.%02d", s, rest)
	}
	return "₦" + s
}
