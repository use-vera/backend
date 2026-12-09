// Package safety is emergency reporting at events. People checked in at a
// date report what they see from inside the venue; reports add up to a
// confidence score; past the event's threshold everyone at the date is
// alerted, by push and in the inbox, unless the host turned automatic
// alerts off. The host and door staff see every report and can resolve the
// emergency or tell the crowd more.
package safety

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/realtime"
	"github.com/use-vera/backend/internal/safety/safetydb"
)

const (
	// GPS fixes vaguer than this can't place someone inside a venue.
	maxAccuracyM = 100
	maxText      = 500
	// Detection, shown to the host and staff, comes at half the alert threshold.
	detectionRatio = 0.5
	// An automatic alert needs this many different people reporting, so a
	// couple of friends can't send a whole venue running.
	minReportersToAlert = 3
)

var categories = []string{"fire", "medical", "security_threat", "structural_collapse", "crowd_crush", "violence", "weather", "other"}

var labels = map[string]string{
	"fire": "Fire", "medical": "Medical emergency", "security_threat": "Security threat",
	"structural_collapse": "Structural collapse", "crowd_crush": "Crowd crush", "violence": "Violence",
	"weather": "Severe weather", "other": "Emergency",
}

// whatToDo is the alert's body: what people should do, not what happened.
var whatToDo = map[string]string{
	"fire":                "Stay calm. Go to the nearest exit and follow the staff's directions.",
	"medical":             "Stay calm. Make way for responders and tell staff if you can help.",
	"security_threat":     "Stay calm. Move away from the area and follow the staff's directions.",
	"structural_collapse": "Stay calm. Move away from the damaged structure and follow the staff's directions.",
	"crowd_crush":         "Stay calm. Move slowly away from the crowd. Don't push. Follow the staff's directions.",
	"violence":            "Stay calm. Move away from the area and follow the staff's directions.",
	"weather":             "Stay calm. Find shelter indoors and follow the staff's directions.",
	"other":               "Stay calm and follow the staff's directions.",
}

// SafetyTopic is the realtime feed of an event's emergencies, for its host and door staff.
func SafetyTopic(eventID string) string { return "safety:" + eventID }

// EventTopic is the event's own feed, which everyone at it may follow.
func EventTopic(eventID string) string { return "event:" + eventID }

// AlertQueue sends a message to the crowd straight after the transaction
// that wrote it commits.
type AlertQueue interface {
	EnqueueEmergencyAlert(ctx context.Context, tx pgx.Tx, broadcastID string) error
}

type Notifier interface {
	Send(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) (int, error)
}

type Publisher interface {
	Publish(ctx context.Context, tx pgx.Tx, events ...realtime.Event) error
}

type Service struct {
	pool      *pgxpool.Pool
	queries   *safetydb.Queries
	queue     AlertQueue
	notifier  Notifier
	publisher Publisher
	now       func() time.Time
}

func NewService(pool *pgxpool.Pool, queue AlertQueue, notifier Notifier, publisher Publisher) *Service {
	return &Service{pool: pool, queries: safetydb.New(pool), queue: queue, notifier: notifier, publisher: publisher, now: time.Now}
}

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

var errNotManager = apierr.New(http.StatusNotFound, "EVENT_NOT_FOUND", "We couldn't find that event, or you don't run it.")

// ---- reporting ----

type Report struct {
	Category    string  `json:"category"`
	Description string  `json:"description"`
	Latitude    float64 `json:"latitude"`
	Longitude   float64 `json:"longitude"`
	AccuracyM   float64 `json:"accuracyM"`
}

func (r *Report) validate() error {
	if !slices.Contains(categories, r.Category) {
		return invalid("category", "category is one of "+strings.Join(categories, ", ")+".")
	}
	r.Description = strings.TrimSpace(r.Description)
	if utf8.RuneCountInString(r.Description) > maxText {
		return invalid("description", fmt.Sprintf("Keep it to %d characters.", maxText))
	}
	if r.Latitude < -90 || r.Latitude > 90 || r.Longitude < -180 || r.Longitude > 180 || (r.Latitude == 0 && r.Longitude == 0) {
		return invalid("latitude", "Send where you are.")
	}
	if r.AccuracyM <= 0 {
		return invalid("accuracyM", "Send how accurate your location is, in metres.")
	}
	return nil
}

// File takes one person's report. They must be checked in at a date that's
// on, with a location good enough to place them inside the venue. Their
// report joins the date's open emergency (or starts one) and the emergency
// is scored straight away, which can alert the crowd.
func (s *Service) File(ctx context.Context, viewer auth.Principal, eventID string, r Report) (string, error) {
	if err := r.validate(); err != nil {
		return "", err
	}
	at, err := s.queries.ReporterAtEvent(ctx, safetydb.ReporterAtEventParams{
		EventID: eventID, UserID: viewer.UserID, Latitude: r.Latitude, Longitude: r.Longitude,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", apierr.Conflict("NOT_CHECKED_IN", "You can report an emergency once your ticket has been scanned at the door, while the event is on.")
	}
	if err != nil {
		return "", err
	}
	switch {
	case !at.EmergencyReports:
		return "", apierr.Conflict("REPORTING_OFF", "The host has turned off emergency reports for this event. Tell the staff near you.")
	case r.AccuracyM > maxAccuracyM:
		return "", apierr.BadRequest("LOCATION_TOO_VAGUE", "Your location isn't precise enough. Move somewhere open and try again.").
			WithDetails(map[string]any{"maxAccuracyM": maxAccuracyM})
	case at.DistanceM > float64(at.GeofenceRadiusM):
		return "", apierr.Conflict("OUTSIDE_VENUE", "You seem to be outside the venue. Reports come from people at the event.")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	emergencyID, err := s.queries.WithTx(tx).FileReport(ctx, safetydb.FileReportParams{
		EventID: at.EventID, DateID: at.DateID, Category: r.Category, UserID: viewer.UserID, TicketID: at.TicketID,
		Description: r.Description, Latitude: r.Latitude, Longitude: r.Longitude, AccuracyM: float32(r.AccuracyM),
	})
	if err != nil {
		return "", err
	}
	if err := s.rescore(ctx, tx, emergencyID); err != nil {
		return "", err
	}
	return emergencyID, tx.Commit(ctx)
}

// rescore works out an open emergency's confidence again, moves it on
// (monitoring, detected, alerted), and writes the alert when this score is
// the one that sends it. Called with each report and, by the worker, as
// reports age.
func (s *Service) rescore(ctx context.Context, tx pgx.Tx, emergencyID string) error {
	q := s.queries.WithTx(tx)
	row, err := q.EmergencyForScoring(ctx, emergencyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // resolved in the meantime
	}
	if err != nil {
		return err
	}
	var reports []report
	if err := json.Unmarshal(row.Reports, &reports); err != nil {
		return err
	}
	now := s.now()
	result := score(reports, now)

	params := safetydb.ScoreEmergencyParams{
		ID: row.ID, Confidence: int16(result.score), Category: row.Category, // #nosec G115 -- 0..100
		ReportCount: int32(len(reports)), ReportsPerMin: float32(result.reportsPerMin), Status: row.Status, // #nosec G115 -- one per person
	}
	if result.category != "" {
		params.Category = result.category
	}
	if result.centroid != nil {
		params.CentroidLat, params.CentroidLng = &result.centroid.lat, &result.centroid.lng
	}
	threshold := float64(row.EmergencyThreshold)
	if params.Status == "monitoring" && float64(result.score) >= threshold*detectionRatio {
		params.Status, params.DetectedAt = "detected", &now
	}
	if (params.Status == "monitoring" || params.Status == "detected") && float64(result.score) >= threshold &&
		result.uniqueReporter >= minReportersToAlert && row.EmergencyAutoAlerts && !row.FalseAlarmEarlier && row.AlertedAt == nil {
		params.Status, params.AlertedAt, params.Alert = "alerted", &now, true
		params.Body = whatToDo[params.Category]
	}
	broadcastID, err := q.ScoreEmergency(ctx, params)
	if err != nil {
		return err
	}
	if broadcastID != "" {
		if err := s.queue.EnqueueEmergencyAlert(ctx, tx, broadcastID); err != nil {
			return err
		}
	}
	return s.publisher.Publish(ctx, tx, realtime.Event{Topic: SafetyTopic(row.EventID), Type: "emergency.changed", Data: map[string]any{
		"id": row.ID, "dateId": row.DateID, "category": params.Category, "status": params.Status,
		"confidence": params.Confidence, "reportCount": params.ReportCount,
	}})
}

// ---- telling the crowd ----

func title(kind, category, eventName string) string {
	if kind == "alert" {
		return labels[category] + " reported at " + eventName
	}
	return eventName + ": safety update"
}

// SendAlert sends one message to everyone at the date: everyone checked
// in, the host and the door staff. It always pushes (safety has no off
// switch) and a retry never sends it twice.
func (s *Service) SendAlert(ctx context.Context, broadcastID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := s.queries.WithTx(tx)
	b, err := q.ClaimBroadcast(ctx, broadcastID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // already sent
	}
	if err != nil {
		return err
	}
	recipients, err := q.BroadcastRecipients(ctx, safetydb.BroadcastRecipientsParams{DateID: b.DateID, EventID: b.EventID})
	if err != nil {
		return err
	}
	kind := notify.KindEmergencyUpdate
	if b.Kind == "alert" {
		kind = notify.KindEmergencyAlert
	}
	heading := title(b.Kind, b.Category, b.EventName)
	notifications := make([]notify.Notification, 0, len(recipients))
	for _, userID := range recipients {
		notifications = append(notifications, notify.Notification{
			// No actor: a block between two people never stops a safety alert.
			UserID: userID, EventID: b.EventID, Kind: kind, Title: heading, Body: b.Body,
			Data:      map[string]string{"eventId": b.EventID, "dateId": b.DateID, "emergencyId": b.EmergencyID},
			DedupeKey: "emergency:" + b.ID,
		})
	}
	sent, err := s.notifier.Send(ctx, tx, notifications...)
	if err != nil {
		return err
	}
	count := int32(sent) // #nosec G115 -- people at one date
	if err := q.SetBroadcastRecipients(ctx, safetydb.SetBroadcastRecipientsParams{ID: b.ID, RecipientCount: &count}); err != nil {
		return err
	}
	message := map[string]any{"emergencyId": b.EmergencyID, "dateId": b.DateID, "category": b.Category, "kind": b.Kind, "title": heading, "body": b.Body}
	if err := s.publisher.Publish(ctx, tx,
		realtime.Event{Topic: EventTopic(b.EventID), Type: "emergency." + b.Kind, Data: message},
		realtime.Event{Topic: SafetyTopic(b.EventID), Type: "emergency.broadcast", Data: map[string]any{"emergencyId": b.EmergencyID, "id": b.ID, "recipientCount": sent}},
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SendPending sends messages written more than olderThan ago that are still
// waiting: the safety net behind the job.
func (s *Service) SendPending(ctx context.Context, olderThan time.Duration) (int, error) {
	ids, err := s.queries.UnsentBroadcasts(ctx, s.now().Add(-olderThan))
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := s.SendAlert(ctx, id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// Tick is the worker's pass: close emergencies whose date is over, score
// the open ones again as their reports age (which can send an alert), and
// send anything the job missed.
func (s *Service) Tick(ctx context.Context) (int, error) {
	if _, err := s.queries.ResolveEnded(ctx); err != nil {
		return 0, err
	}
	open, err := s.queries.OpenEmergencies(ctx)
	if err != nil {
		return 0, err
	}
	for _, id := range open {
		if err := s.rescoreOne(ctx, id); err != nil {
			slog.ErrorContext(ctx, "safety: scoring failed", "emergency", id, "error", err)
		}
	}
	return s.SendPending(ctx, 20*time.Second)
}

func (s *Service) rescoreOne(ctx context.Context, emergencyID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := s.rescore(ctx, tx, emergencyID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Broadcast is the host or a door person telling everyone at the date
// something. The first message on an emergency that hasn't alerted yet is
// the alert.
func (s *Service) Broadcast(ctx context.Context, manager auth.Principal, eventID, emergencyID, message string) (string, error) {
	message = strings.TrimSpace(message)
	if message == "" || utf8.RuneCountInString(message) > maxText {
		return "", invalid("message", fmt.Sprintf("Write 1 to %d characters.", maxText))
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).AddBroadcast(ctx, safetydb.AddBroadcastParams{
		Body: message, SenderID: &manager.UserID, EmergencyID: emergencyID, EventID: eventID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errEmergencyNotFound
	}
	if err != nil {
		return "", err
	}
	if err := s.queue.EnqueueEmergencyAlert(ctx, tx, row.ID); err != nil {
		return "", err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: manager.UserID, Action: "safety.broadcast", SubjectType: "emergency", SubjectID: emergencyID,
		Metadata: map[string]any{"kind": row.Kind, "broadcastId": row.ID},
	}); err != nil {
		return "", err
	}
	return row.ID, tx.Commit(ctx)
}

var errEmergencyNotFound = apierr.New(http.StatusNotFound, "EMERGENCY_NOT_FOUND", "We couldn't find that emergency, or you don't run this event.")

// Resolve closes an emergency. A false alarm is recorded as one.
func (s *Service) Resolve(ctx context.Context, manager auth.Principal, eventID, emergencyID string, falseAlarm bool, note string) error {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > maxText {
		return invalid("note", fmt.Sprintf("Keep the note to %d characters.", maxText))
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, err = s.queries.WithTx(tx).ResolveEmergency(ctx, safetydb.ResolveEmergencyParams{
		EmergencyID: emergencyID, EventID: eventID, ManagerID: manager.UserID, FalseAlarm: falseAlarm, Note: note,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return apierr.New(http.StatusNotFound, "EMERGENCY_NOT_FOUND", "We couldn't find an open emergency there, or you don't run this event.")
	}
	if err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: manager.UserID, Action: "safety.resolved", SubjectType: "emergency", SubjectID: emergencyID,
		Metadata: map[string]any{"falseAlarm": falseAlarm},
	}); err != nil {
		return err
	}
	if err := s.publisher.Publish(ctx, tx, realtime.Event{Topic: SafetyTopic(eventID), Type: "emergency.changed",
		Data: map[string]any{"id": emergencyID, "status": "resolved"}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- reading ----

type Settings struct {
	ReportsEnabled bool `json:"reportsEnabled"`
	AutoAlerts     bool `json:"autoAlerts"`
	Threshold      int  `json:"threshold"`
}

type Overview struct {
	EventID     string          `json:"eventId"`
	EventName   string          `json:"eventName"`
	IsHost      bool            `json:"isHost"`
	Settings    Settings        `json:"settings"`
	Geofence    Geofence        `json:"geofence"`
	Emergencies json.RawMessage `json:"emergencies"`
}

type Geofence struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	RadiusM   int32   `json:"radiusM"`
}

// Overview is an event's safety page for its host and door staff: the
// settings and every emergency, newest first. One query.
func (s *Service) Overview(ctx context.Context, viewer auth.Principal, eventID string) (Overview, error) {
	row, err := s.queries.ManagerView(ctx, safetydb.ManagerViewParams{ViewerID: viewer.UserID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Overview{}, errNotManager
	}
	if err != nil {
		return Overview{}, err
	}
	return Overview{
		EventID: row.ID, EventName: row.Name, IsHost: row.IsHost,
		Settings:    Settings{ReportsEnabled: row.EmergencyReports, AutoAlerts: row.EmergencyAutoAlerts, Threshold: int(row.EmergencyThreshold)},
		Geofence:    Geofence{Latitude: row.Latitude, Longitude: row.Longitude, RadiusM: row.GeofenceRadiusM},
		Emergencies: row.Emergencies,
	}, nil
}

type SettingsPatch struct {
	ReportsEnabled *bool `json:"reportsEnabled"`
	AutoAlerts     *bool `json:"autoAlerts"`
	Threshold      *int  `json:"threshold"`
}

// UpdateSettings is for the host only; door staff run emergencies but
// don't change how they're raised.
func (s *Service) UpdateSettings(ctx context.Context, host auth.Principal, eventID string, patch SettingsPatch) (Settings, error) {
	params := safetydb.UpdateSafetySettingsParams{EventID: eventID, HostID: host.UserID, ReportsEnabled: patch.ReportsEnabled, AutoAlerts: patch.AutoAlerts}
	if patch.Threshold != nil {
		if *patch.Threshold < 40 || *patch.Threshold > 100 {
			return Settings{}, invalid("threshold", "The threshold is between 40 and 100.")
		}
		threshold := int16(*patch.Threshold) // #nosec G115 -- 40..100
		params.Threshold = &threshold
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Settings{}, err
	}
	defer tx.Rollback(ctx)
	row, err := s.queries.WithTx(tx).UpdateSafetySettings(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		if staff, _ := s.queries.MayManage(ctx, safetydb.MayManageParams{EventID: eventID, ViewerID: host.UserID}); staff {
			return Settings{}, apierr.New(http.StatusForbidden, "HOST_ONLY", "Only the host can change emergency settings.")
		}
		return Settings{}, errNotManager
	}
	if err != nil {
		return Settings{}, err
	}
	settings := Settings{ReportsEnabled: row.EmergencyReports, AutoAlerts: row.EmergencyAutoAlerts, Threshold: int(row.EmergencyThreshold)}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: host.UserID, Action: "safety.settings_changed", SubjectType: "event", SubjectID: eventID,
		Metadata: map[string]any{"reportsEnabled": settings.ReportsEnabled, "autoAlerts": settings.AutoAlerts, "threshold": settings.Threshold},
	}); err != nil {
		return Settings{}, err
	}
	return settings, tx.Commit(ctx)
}

type Detail struct {
	ID             string          `json:"id"`
	EventID        string          `json:"eventId"`
	DateID         string          `json:"dateId"`
	Category       string          `json:"category"`
	Label          string          `json:"label"`
	Status         string          `json:"status"`
	Confidence     int16           `json:"confidence"`
	ReportCount    int32           `json:"reportCount"`
	ReportsPerMin  float32         `json:"reportsPerMinute"`
	Centroid       *point2         `json:"centroid"`
	DetectedAt     *time.Time      `json:"detectedAt"`
	AlertedAt      *time.Time      `json:"alertedAt"`
	ResolvedAt     *time.Time      `json:"resolvedAt"`
	FalseAlarm     bool            `json:"falseAlarm"`
	ResolutionNote string          `json:"resolutionNote"`
	CreatedAt      time.Time       `json:"createdAt"`
	Geofence       Geofence        `json:"geofence"`
	Reports        json.RawMessage `json:"reports"`
	Broadcasts     json.RawMessage `json:"broadcasts"`
}

type point2 struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// Detail is one emergency for the host and door staff: every report, who
// sent it and from where, and what the crowd has been told. One query.
func (s *Service) Detail(ctx context.Context, viewer auth.Principal, eventID, emergencyID string) (Detail, error) {
	row, err := s.queries.EmergencyDetail(ctx, safetydb.EmergencyDetailParams{EmergencyID: emergencyID, EventID: eventID, ViewerID: viewer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Detail{}, errEmergencyNotFound
	}
	if err != nil {
		return Detail{}, err
	}
	d := Detail{
		ID: row.ID, EventID: row.EventID, DateID: row.DateID, Category: row.Category, Label: labels[row.Category], Status: row.Status,
		Confidence: row.Confidence, ReportCount: row.ReportCount, ReportsPerMin: row.ReportsPerMin,
		DetectedAt: row.DetectedAt, AlertedAt: row.AlertedAt, ResolvedAt: row.ResolvedAt, FalseAlarm: row.FalseAlarm,
		ResolutionNote: row.ResolutionNote, CreatedAt: row.CreatedAt,
		Geofence: Geofence{Latitude: row.Latitude, Longitude: row.Longitude, RadiusM: row.GeofenceRadiusM},
		Reports:  row.Reports, Broadcasts: row.Broadcasts,
	}
	if row.CentroidLat != nil && row.CentroidLng != nil {
		d.Centroid = &point2{Latitude: *row.CentroidLat, Longitude: *row.CentroidLng}
	}
	return d, nil
}

type Alert struct {
	EmergencyID string     `json:"emergencyId"`
	DateID      string     `json:"dateId"`
	Category    string     `json:"category"`
	Label       string     `json:"label"`
	Title       string     `json:"title"`
	Body        string     `json:"body"`
	AlertedAt   *time.Time `json:"alertedAt"`
	SaidAt      time.Time  `json:"saidAt"`
}

// ActiveAlert is what someone at the event sees: the emergency the crowd
// was alerted to, and the latest word on it; nil when there's none. People
// aren't shown anything before the crowd is alerted. One query.
func (s *Service) ActiveAlert(ctx context.Context, viewer auth.Principal, eventID string) (*Alert, error) {
	row, err := s.queries.ActiveAlert(ctx, safetydb.ActiveAlertParams{EventID: eventID, ViewerID: viewer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &Alert{
		EmergencyID: row.ID, DateID: row.DateID, Category: row.Category, Label: labels[row.Category],
		Title: title(row.Kind, row.Category, row.EventName), Body: row.Body, AlertedAt: row.AlertedAt, SaidAt: row.SaidAt,
	}, nil
}

// MayFollow lets the realtime socket give an event's safety feed only to
// its host and door staff.
func (s *Service) MayFollow(ctx context.Context, userID, eventID string) (bool, error) {
	return s.queries.MayManage(ctx, safetydb.MayManageParams{EventID: eventID, ViewerID: userID})
}
