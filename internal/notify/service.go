// Package notify is the inbox and push. A feature calls Send inside the
// transaction that makes the change, so a notification exists exactly when
// the change does. The push itself is a job the worker runs afterwards.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
	"github.com/use-vera/backend/internal/notify/notifydb"
	"github.com/use-vera/backend/internal/realtime"
	"github.com/use-vera/backend/internal/secure"
)

// Topic is the push switch a kind of notification answers to. A kind with
// no topic always pushes: tickets, money and safety can't be muted.
type Topic string

const (
	TopicNone      Topic = ""
	TopicReminders Topic = "reminders"
	TopicResale    Topic = "resale"
	TopicEventChat Topic = "event_chat"
	TopicSocial    Topic = "social"
	TopicWatches   Topic = "watches"
	TopicHosts     Topic = "hosts"
)

// Kind names what happened. The app picks the icon and the screen from it.
type Kind string

const (
	KindFollowed          Kind = "followed"
	KindHostPublished     Kind = "host_published"
	KindDoorStaffAdded    Kind = "door_staff_added"
	KindEventReminder     Kind = "event_reminder"
	KindEventUpdate       Kind = "event_update"
	KindWaitlistOpen      Kind = "waitlist_open"
	KindWaitlistResale    Kind = "waitlist_resale"
	KindSavedResale       Kind = "saved_resale"
	KindResaleBid         Kind = "resale_bid"
	KindResaleBidAccepted Kind = "resale_bid_accepted"
	KindResaleSold        Kind = "resale_sold"
	KindTicketReceived    Kind = "ticket_received"
	KindDirectMessage     Kind = "direct_message"
	KindEventChatMention  Kind = "event_chat_mention"
	KindPostComment       Kind = "post_comment"
	KindTogetherInvite    Kind = "together_invite"
	KindTogetherJoined    Kind = "together_joined"
	KindTogetherNudge     Kind = "together_nudge"
	KindTogetherPaid      Kind = "together_paid"
	KindEmergencyAlert    Kind = "emergency_alert"
	KindEmergencyUpdate   Kind = "emergency_update"
	// Vendors at events: an invitation to a vendor, a request to an
	// organiser, and every later step for either side.
	KindStallInvite  Kind = "stall_invite"
	KindStallRequest Kind = "stall_request"
	KindStallUpdate  Kind = "stall_update"
	// Ordering from a stall: a new order for the vendor, and what happens to
	// it for the buyer.
	KindStallOrder       Kind = "stall_order"
	KindStallOrderUpdate Kind = "stall_order_update"
	// What Vera's team said about a banner, or its money coming back.
	KindAdUpdate Kind = "ad_update"
)

var topics = map[Kind]Topic{
	KindFollowed:          TopicSocial,
	KindHostPublished:     TopicHosts,
	KindDoorStaffAdded:    TopicNone,
	KindEventReminder:     TopicReminders,
	KindEventUpdate:       TopicNone,
	KindWaitlistOpen:      TopicWatches,
	KindWaitlistResale:    TopicWatches,
	KindSavedResale:       TopicWatches,
	KindResaleBid:         TopicResale,
	KindResaleBidAccepted: TopicResale,
	// Their ticket isn't theirs any more, and money is coming: always tell them.
	KindResaleSold:       TopicNone,
	KindTicketReceived:   TopicNone,
	KindDirectMessage:    TopicSocial,
	KindEventChatMention: TopicEventChat,
	KindPostComment:      TopicEventChat,
	// Going together is about tickets and money between friends: it
	// always pushes, as in v1.
	KindTogetherInvite: TopicNone,
	KindTogetherJoined: TopicNone,
	KindTogetherNudge:  TopicNone,
	KindTogetherPaid:   TopicNone,
	// Safety always pushes.
	KindEmergencyAlert:  TopicNone,
	KindEmergencyUpdate: TopicNone,
	// Business between organisers and vendors: always tell them.
	KindStallInvite:  TopicNone,
	KindStallRequest: TopicNone,
	KindStallUpdate:  TopicNone,
	// Someone is waiting on both: always tell them.
	KindStallOrder:       TopicNone,
	KindStallOrderUpdate: TopicNone,
	// Something they paid for: always tell them.
	KindAdUpdate: TopicNone,
}

// pushOnly kinds light up the phone but stay out of the inbox: messages are
// read in the conversation list, which keeps its own unread counts, and a
// stall's new orders are in its queue.
var pushOnly = map[Kind]bool{KindDirectMessage: true, KindStallOrder: true}

const (
	maxTitle = 120
	maxBody  = 400
	// Read or not, notifications older than this are deleted.
	keepFor = 90 * 24 * time.Hour
	// Push-only notifications are only needed until their push has gone.
	keepPushOnlyFor = 24 * time.Hour
)

// Notification is one thing to tell one person.
type Notification struct {
	UserID string
	Kind   Kind
	Title  string
	Body   string
	// Data says where tapping it goes. Ids only: it travels through Expo
	// and Apple or Google, so nothing personal goes in it.
	Data    map[string]string
	ActorID string
	EventID string
	// DedupeKey makes a sender that can run twice (a timer, a retry) send
	// once: a second notification with the same key for the same person is
	// dropped.
	DedupeKey string
}

// PushQueue queues the push for stored notifications inside the caller's
// transaction, so a rolled-back change never pushes.
type PushQueue interface {
	EnqueuePush(ctx context.Context, tx pgx.Tx, notificationIDs []string) error
}

// Publisher tells open apps about new notifications when tx commits.
type Publisher interface {
	Publish(ctx context.Context, tx pgx.Tx, events ...realtime.Event) error
}

type Service struct {
	pool      *pgxpool.Pool
	queries   *notifydb.Queries
	queue     PushQueue
	publisher Publisher
	cipher    *secure.FieldCipher
	expo      *Expo
	now       func() time.Time
}

func NewService(pool *pgxpool.Pool, queue PushQueue, publisher Publisher, cipher *secure.FieldCipher, expo *Expo) *Service {
	return &Service{pool: pool, queries: notifydb.New(pool), queue: queue, publisher: publisher, cipher: cipher, expo: expo, now: time.Now}
}

// CreatedEvent is what an open app hears when a notification arrives: the
// inbox item, without the actor's profile (the inbox has that).
type CreatedEvent struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"`
	Title     string            `json:"title"`
	Body      string            `json:"body"`
	Data      map[string]string `json:"data"`
	ActorID   *string           `json:"actorId"`
	EventID   *string           `json:"eventId"`
	CreatedAt time.Time         `json:"createdAt"`
}

// PushTokenContext binds a stored push token to its session, so a sealed
// token copied onto another session row won't open. identity seals with it.
func PushTokenContext(sessionID string) string { return "sessions.push_token:" + sessionID }

type insertItem struct {
	UserID    string            `json:"user_id"`
	Kind      string            `json:"kind"`
	Topic     string            `json:"topic"`
	Title     string            `json:"title"`
	Body      string            `json:"body"`
	Data      map[string]string `json:"data"`
	ActorID   *string           `json:"actor_id"`
	EventID   *string           `json:"event_id"`
	DedupeKey string            `json:"dedupe_key"`
	InInbox   bool              `json:"in_inbox"`
}

// Send stores the notifications in tx and queues their push. People who
// are gone, or who have blocked the actor (or been blocked by them), are
// skipped. It returns how many were stored.
func (s *Service) Send(ctx context.Context, tx pgx.Tx, notifications ...Notification) (int, error) {
	if len(notifications) == 0 {
		return 0, nil
	}
	items := make([]insertItem, 0, len(notifications))
	for _, n := range notifications {
		topic, known := topics[n.Kind]
		if !known {
			return 0, fmt.Errorf("notify: unknown kind %q", n.Kind)
		}
		if n.UserID == "" || n.UserID == n.ActorID {
			continue // nobody is told about their own actions
		}
		item := insertItem{
			UserID: n.UserID, Kind: string(n.Kind), Topic: string(topic),
			Title: clip(n.Title, maxTitle), Body: clip(n.Body, maxBody),
			Data: n.Data, DedupeKey: n.DedupeKey, InInbox: !pushOnly[n.Kind],
		}
		if item.Title == "" || item.Body == "" {
			return 0, fmt.Errorf("notify: %s needs a title and a body", n.Kind)
		}
		if n.ActorID != "" {
			item.ActorID = &n.ActorID
		}
		if n.EventID != "" {
			item.EventID = &n.EventID
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		return 0, nil
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return 0, err
	}
	rows, err := s.queries.WithTx(tx).InsertNotifications(ctx, encoded)
	if err != nil {
		return 0, fmt.Errorf("notify: storing notifications: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}
	ids := make([]string, 0, len(rows))
	events := make([]realtime.Event, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		if !row.InInbox {
			continue // the feature that made it tells open apps itself
		}
		created := CreatedEvent{ID: row.ID, Kind: row.Kind, Title: row.Title, Body: row.Body, ActorID: row.ActorID, EventID: row.EventID, CreatedAt: row.CreatedAt}
		if err := json.Unmarshal(row.Data, &created.Data); err != nil {
			return 0, err
		}
		events = append(events, realtime.Event{Topic: realtime.UserTopic(row.UserID), Type: "notification.created", Data: created})
	}
	if err := s.queue.EnqueuePush(ctx, tx, ids); err != nil {
		return 0, err
	}
	if s.publisher != nil {
		if err := s.publisher.Publish(ctx, tx, events...); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

// clip shortens text that a person wrote (a name, an event title) to fit,
// cutting at a rune and marking the cut.
func clip(text string, max int) string {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	runes := []rune(text)
	return strings.TrimSpace(string(runes[:max-1])) + "…"
}

// ---- the inbox ----

type Actor struct {
	ID        string  `json:"id"`
	FullName  string  `json:"fullName"`
	Handle    *string `json:"handle"`
	AvatarURL *string `json:"avatarUrl"`
}

type Item struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"`
	Title     string            `json:"title"`
	Body      string            `json:"body"`
	Data      map[string]string `json:"data"`
	Actor     *Actor            `json:"actor"`
	EventID   *string           `json:"eventId"`
	CreatedAt time.Time         `json:"createdAt"`
	ReadAt    *time.Time        `json:"readAt"`
}

type Page struct {
	Items       []Item  `json:"items"`
	NextCursor  *string `json:"nextCursor"`
	UnreadCount int32   `json:"unreadCount"`
}

var errBadCursor = apierr.BadRequest("VALIDATION_FAILED", "That page link isn't valid.")

// Inbox is one page of the person's notifications, newest first.
func (s *Service) Inbox(ctx context.Context, principal auth.Principal, rawCursor string, limit int32) (Page, error) {
	params := notifydb.InboxParams{UserID: principal.UserID, RowLimit: limit + 1}
	if rawCursor != "" {
		at, id, err := cursor.Decode(rawCursor)
		if err != nil {
			return Page{}, errBadCursor
		}
		params.BeforeAt, params.BeforeID = at, id
	}
	rows, err := s.queries.Inbox(ctx, params)
	if err != nil {
		return Page{}, err
	}
	page := Page{Items: make([]Item, 0, len(rows))}
	if len(rows) == 0 {
		// An empty page carries no count, so ask for it separately.
		if page.UnreadCount, err = s.queries.UnreadCount(ctx, principal.UserID); err != nil {
			return Page{}, err
		}
		return page, nil
	}
	page.UnreadCount = rows[0].UnreadCount
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next := cursor.Encode(last.CreatedAt, last.ID)
		page.NextCursor = &next
	}
	for _, row := range rows {
		item := Item{ID: row.ID, Kind: row.Kind, Title: row.Title, Body: row.Body, EventID: row.EventID, CreatedAt: row.CreatedAt, ReadAt: row.ReadAt, Data: map[string]string{}}
		if err := json.Unmarshal(row.Data, &item.Data); err != nil {
			return Page{}, fmt.Errorf("notify: reading data of %s: %w", row.ID, err)
		}
		if row.ActorID != nil && row.ActorFullName != nil {
			item.Actor = &Actor{ID: *row.ActorID, FullName: *row.ActorFullName, Handle: row.ActorHandle, AvatarURL: row.ActorAvatarUrl}
		}
		page.Items = append(page.Items, item)
	}
	return page, nil
}

// MarkRead marks one of the person's notifications read. Someone else's
// looks exactly like one that doesn't exist; one already read is fine.
func (s *Service) MarkRead(ctx context.Context, principal auth.Principal, id string) (int32, error) {
	if _, err := s.queries.MarkRead(ctx, notifydb.MarkReadParams{ID: id, UserID: principal.UserID}); err != nil {
		return 0, err
	}
	return s.queries.UnreadCount(ctx, principal.UserID)
}

func (s *Service) MarkAllRead(ctx context.Context, principal auth.Principal) error {
	_, err := s.queries.MarkAllRead(ctx, principal.UserID)
	return err
}

// ---- the worker's side ----

// Deliver pushes stored notifications to every phone that should get them.
// Phones Expo says are gone lose their token. It runs in the worker.
// recordPushes notes the phones a batch reached.
func (s *Service) recordPushes(ctx context.Context, notificationIDs, sessionIDs []string) error {
	type reached struct {
		NotificationID string `json:"notification_id"`
		SessionID      string `json:"session_id"`
	}
	rows := make([]reached, len(notificationIDs))
	for i := range notificationIDs {
		rows[i] = reached{NotificationID: notificationIDs[i], SessionID: sessionIDs[i]}
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return s.queries.RecordPushes(ctx, encoded)
}

func (s *Service) Deliver(ctx context.Context, notificationIDs []string) error {
	targets, err := s.queries.PushTargets(ctx, notificationIDs)
	if err != nil {
		return err
	}
	messages := make([]PushMessage, 0, len(targets))
	sessions := make([]string, 0, len(targets))
	notifications := make([]string, 0, len(targets))
	for _, target := range targets {
		token, err := s.cipher.Decrypt(target.TokenEncrypted, PushTokenContext(target.SessionID))
		if err != nil {
			// A token that won't open can never be sent to; drop it rather
			// than fail everyone else's push.
			slog.Warn("dropping a push token that won't open", "session_id", target.SessionID)
			if err := s.queries.ForgetPushTokens(ctx, []string{target.SessionID}); err != nil {
				return err
			}
			continue
		}
		data := map[string]any{"notificationId": target.NotificationID, "kind": target.Kind}
		var extra map[string]string
		if err := json.Unmarshal(target.Data, &extra); err != nil {
			return fmt.Errorf("notify: reading data of %s: %w", target.NotificationID, err)
		}
		for key, value := range extra {
			data[key] = value
		}
		if target.EventID != nil {
			data["eventId"] = *target.EventID
		}
		badge := int(target.Badge)
		messages = append(messages, PushMessage{
			To: token, Title: target.Title, Body: target.Body, Data: data,
			Sound: "default", Badge: &badge, ChannelID: "default",
		})
		sessions = append(sessions, target.SessionID)
		notifications = append(notifications, target.NotificationID)
	}

	var gone []string
	var failed error
	for start := 0; start < len(messages); start += ExpoBatch {
		end := min(start+ExpoBatch, len(messages))
		results, err := s.expo.Send(ctx, messages[start:end])
		if err != nil {
			// Later batches still go; the job is retried for the failure.
			failed = errors.Join(failed, err)
			continue
		}
		for i, result := range results {
			if result.Unregistered {
				gone = append(gone, sessions[start+i])
			}
		}
		// Expo took this batch: a retry of the job won't send it again.
		if err := s.recordPushes(ctx, notifications[start:end], sessions[start:end]); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	if len(gone) > 0 {
		if err := s.queries.ForgetPushTokens(ctx, gone); err != nil {
			return err
		}
	}
	return failed
}

// SendReminders tells ticket holders their date is coming up, at the times
// they chose. Runs every minute; each reminder goes once.
func (s *Service) SendReminders(ctx context.Context) (int, error) {
	due, err := s.queries.DueReminders(ctx)
	if err != nil || len(due) == 0 {
		return 0, err
	}
	notifications := make([]Notification, 0, len(due))
	for _, row := range due {
		notifications = append(notifications, Notification{
			UserID: row.UserID, Kind: KindEventReminder, EventID: row.EventID,
			Title: row.EventName, Body: reminderBody(s.now(), row.StartsAt, row.Timezone),
			Data:      map[string]string{"dateId": row.DateID},
			DedupeKey: fmt.Sprintf("reminder:%s:%d", row.DateID, row.OffsetMinutes),
		})
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	sent, err := s.Send(ctx, tx, notifications...)
	if err != nil {
		return 0, err
	}
	return sent, tx.Commit(ctx)
}

func reminderBody(now, startsAt time.Time, timezone string) string {
	location, err := time.LoadLocation(timezone)
	if err != nil {
		location = time.UTC
	}
	local := startsAt.In(location)
	at := local.Format("3:04 PM")
	left := startsAt.Sub(now)
	switch {
	case left < time.Hour:
		minutes := max(int(left.Round(time.Minute).Minutes()), 1)
		return fmt.Sprintf("It starts in %d minutes, at %s.", minutes, at)
	case left < 12*time.Hour:
		hours := int(left.Round(time.Hour).Hours())
		if hours == 1 {
			return fmt.Sprintf("It starts in an hour, at %s.", at)
		}
		return fmt.Sprintf("It starts in %d hours, at %s.", hours, at)
	}
	today := now.In(location)
	days := calendarDays(today, local)
	switch days {
	case 0:
		return fmt.Sprintf("It's today at %s.", at)
	case 1:
		return fmt.Sprintf("It's tomorrow at %s.", at)
	default:
		return fmt.Sprintf("It's on %s at %s.", local.Format("Monday 2 January"), at)
	}
}

// calendarDays counts midnights between two times in the same zone.
func calendarDays(from, to time.Time) int {
	a := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	b := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	return int(b.Sub(a).Hours() / 24)
}

// Cleanup deletes notifications past their keeping time, a batch at a time.
func (s *Service) Cleanup(ctx context.Context) (int, error) {
	now := s.now()
	deleted, err := s.queries.DeleteOldNotifications(ctx, notifydb.DeleteOldNotificationsParams{
		Before: now.Add(-keepFor), PushOnlyBefore: now.Add(-keepPushOnlyFor),
	})
	return int(deleted), err
}
