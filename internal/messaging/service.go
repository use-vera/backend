// Package messaging is conversations: direct messages between two people,
// and (with Together) group chats. Sending is an HTTP request; open apps
// hear about it over the realtime socket, and phones get a push.
package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
	"github.com/use-vera/backend/internal/messaging/messagingdb"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/realtime"
)

const (
	maxBody = 2000
	// How much of a message shows in a push or the conversation list.
	previewLength = 120
)

var (
	errConversationNotFound = apierr.New(404, "CONVERSATION_NOT_FOUND", "That conversation doesn't exist.")
	errMessageNotFound      = apierr.New(404, "MESSAGE_NOT_FOUND", "That message doesn't exist, or isn't yours to change.")
	errUserNotFound         = apierr.New(404, "USER_NOT_FOUND", "We couldn't find that person.")
	errClosed               = apierr.New(403, "CONVERSATION_CLOSED", "You can't send messages in this conversation.")
	errBadCursor            = apierr.BadRequest("VALIDATION_FAILED", "That page link isn't valid.")
)

// Notifier puts a push on the phones of the people a message is for.
type Notifier interface {
	Send(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) (int, error)
}

// Publisher tells open apps, when the change commits.
type Publisher interface {
	Publish(ctx context.Context, tx pgx.Tx, events ...realtime.Event) error
}

type Service struct {
	pool      *pgxpool.Pool
	queries   *messagingdb.Queries
	notifier  Notifier
	publisher Publisher
}

func NewService(pool *pgxpool.Pool, notifier Notifier, publisher Publisher) *Service {
	return &Service{pool: pool, queries: messagingdb.New(pool), notifier: notifier, publisher: publisher}
}

// ConversationTopic is where a conversation's messages are published. Only
// its members may follow it.
func ConversationTopic(conversationID string) string { return "conversation:" + conversationID }

// MayFollow is the realtime authorizer for conversation topics.
func (s *Service) MayFollow(ctx context.Context, userID, conversationID string) (bool, error) {
	return s.queries.IsMember(ctx, messagingdb.IsMemberParams{ConversationID: conversationID, UserID: userID})
}

// ---- shapes ----

type Person struct {
	ID        string  `json:"id"`
	FullName  string  `json:"fullName"`
	Handle    *string `json:"handle"`
	AvatarURL string  `json:"avatarUrl"`
}

type EventCard struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	ImageURL string    `json:"imageUrl"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
	// Status is "published" or "cancelled".
	Status string `json:"status"`
}

type ReplyPreview struct {
	ID         string  `json:"id"`
	Body       string  `json:"body"`
	SenderName *string `json:"senderName"`
	Deleted    bool    `json:"deleted"`
}

// Mention is someone a message called out.
type Mention struct {
	ID       string  `json:"id"`
	FullName string  `json:"fullName"`
	Handle   *string `json:"handle"`
}

type Message struct {
	ID             string        `json:"id"`
	ConversationID string        `json:"conversationId"`
	Sender         *Person       `json:"sender"`
	Body           string        `json:"body"`
	Event          *EventCard    `json:"event"`
	ReplyTo        *ReplyPreview `json:"replyTo"`
	ClientID       *string       `json:"clientId"`
	CreatedAt      time.Time     `json:"createdAt"`
	EditedAt       *time.Time    `json:"editedAt"`
	Deleted        bool          `json:"deleted"`
	// In event chats: who was called out, and whether the host called
	// out everyone.
	Mentions         []Mention `json:"mentions"`
	MentionsEveryone bool      `json:"mentionsEveryone"`
}

type LastMessage struct {
	ID        string    `json:"id"`
	SenderID  *string   `json:"senderId"`
	Preview   string    `json:"preview"`
	HasEvent  bool      `json:"hasEvent"`
	Deleted   bool      `json:"deleted"`
	CreatedAt time.Time `json:"createdAt"`
}

type Conversation struct {
	ID    string  `json:"id"`
	Kind  string  `json:"kind"`
	Title *string `json:"title"`
	// The other person, in a direct conversation.
	With        *Person      `json:"with"`
	LastMessage *LastMessage `json:"lastMessage"`
	UnreadCount int32        `json:"unreadCount"`
	Muted       bool         `json:"muted"`
	UpdatedAt   time.Time    `json:"updatedAt"`
}

func person(id, fullName, handle, avatarURL *string) *Person {
	if id == nil || fullName == nil {
		return nil
	}
	p := &Person{ID: *id, FullName: *fullName, Handle: handle}
	if avatarURL != nil {
		p.AvatarURL = *avatarURL
	}
	return p
}

func messageFrom(row messagingdb.MessagesPageRow) (Message, error) {
	m := Message{
		ID: row.ID, ConversationID: row.ConversationID, Body: row.Body, ClientID: row.ClientID,
		CreatedAt: row.CreatedAt, EditedAt: row.EditedAt, Deleted: row.DeletedAt != nil,
		Sender:           person(row.SenderID, row.SenderFullName, row.SenderHandle, row.SenderAvatarUrl),
		MentionsEveryone: row.MentionsEveryone, Mentions: []Mention{},
	}
	if err := json.Unmarshal(row.Mentioned, &m.Mentions); err != nil {
		return Message{}, fmt.Errorf("messaging: reading mentions of %s: %w", row.ID, err)
	}
	if row.EventID != nil && row.EventName != nil && len(row.EventDate) > 0 {
		m.Event = &EventCard{ID: *row.EventID, Name: *row.EventName, Status: "published"}
		if err := json.Unmarshal(row.EventDate, m.Event); err != nil {
			return Message{}, fmt.Errorf("messaging: reading the event card of %s: %w", row.ID, err)
		}
		if row.EventImageUrl != nil {
			m.Event.ImageURL = *row.EventImageUrl
		}
		if row.EventStatus != nil {
			m.Event.Status = *row.EventStatus
		}
	}
	if row.ReplyToID != nil {
		m.ReplyTo = &ReplyPreview{ID: *row.ReplyToID, Body: row.ReplyBody, SenderName: row.ReplySenderName, Deleted: row.ReplyDeletedAt != nil}
		if m.ReplyTo.Deleted {
			m.ReplyTo.Body = ""
		}
	}
	return m, nil
}

// messages turns a page of rows into messages.
func messages(rows []messagingdb.MessagesPageRow) ([]Message, error) {
	out := make([]Message, 0, len(rows))
	for _, row := range rows {
		m, err := messageFrom(row)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func preview(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= previewLength {
		return text
	}
	return string([]rune(text)[:previewLength-1]) + "…"
}

// ---- conversations ----

// StartDirect opens the conversation with someone, making it the first
// time. Someone who blocked you, or whom you blocked, can't be found.
func (s *Service) StartDirect(ctx context.Context, viewer auth.Principal, userID string) (string, error) {
	if userID == viewer.UserID {
		return "", apierr.BadRequest("MESSAGE_SELF", "You can't message yourself.")
	}
	id, err := s.queries.StartDirect(ctx, messagingdb.StartDirectParams{ViewerID: viewer.UserID, TargetID: userID})
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", errUserNotFound
	}
	return id, nil
}

type ConversationList struct {
	Items               []Conversation `json:"items"`
	NextCursor          *string        `json:"nextCursor"`
	UnreadConversations int32          `json:"unreadConversations"`
}

// escapeLike makes a search match its words literally.
func escapeLike(text string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text)
}

func (s *Service) List(ctx context.Context, viewer auth.Principal, search, rawCursor string, limit int32) (ConversationList, error) {
	params := messagingdb.ListConversationsParams{ViewerID: viewer.UserID, Search: escapeLike(search), RowLimit: limit + 1}
	if rawCursor != "" {
		at, id, err := cursor.Decode(rawCursor)
		if err != nil {
			return ConversationList{}, errBadCursor
		}
		params.BeforeAt, params.BeforeID = at, id
	}
	rows, err := s.queries.ListConversations(ctx, params)
	if err != nil {
		return ConversationList{}, err
	}
	list := ConversationList{Items: make([]Conversation, 0, len(rows))}
	if len(rows) == 0 {
		summary, err := s.queries.UnreadSummary(ctx, viewer.UserID)
		if err != nil {
			return ConversationList{}, err
		}
		list.UnreadConversations = summary.Conversations
		return list, nil
	}
	list.UnreadConversations = rows[0].UnreadConversations
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next := cursor.Encode(last.SortAt, last.ID)
		list.NextCursor = &next
	}
	for _, row := range rows {
		c := Conversation{
			ID: row.ID, Kind: row.Kind, Title: row.Title, UnreadCount: row.UnreadCount, Muted: row.Muted, UpdatedAt: row.SortAt,
			With: person(row.OtherID, row.OtherFullName, row.OtherHandle, row.OtherAvatarUrl),
		}
		if row.LastMessageID != nil && row.LastAt != nil {
			c.LastMessage = &LastMessage{
				ID: *row.LastMessageID, SenderID: row.LastSenderID, Preview: preview(row.LastBody),
				HasEvent: row.LastEventID != nil, Deleted: row.LastDeletedAt != nil, CreatedAt: *row.LastAt,
			}
		}
		list.Items = append(list.Items, c)
	}
	return list, nil
}

type UnreadSummary struct {
	Conversations int32 `json:"conversations"`
	Messages      int32 `json:"messages"`
}

func (s *Service) Unread(ctx context.Context, viewer auth.Principal) (UnreadSummary, error) {
	row, err := s.queries.UnreadSummary(ctx, viewer.UserID)
	return UnreadSummary{Conversations: row.Conversations, Messages: row.Messages}, err
}

// Thread is a conversation screen: who it's with, whether you can still
// write, and the newest messages.
type Thread struct {
	Conversation Conversation `json:"conversation"`
	CanSend      bool         `json:"canSend"`
	LastReadAt   *time.Time   `json:"lastReadAt"`
	Messages     []Message    `json:"messages"`
	NextCursor   *string      `json:"nextCursor"`
}

func (s *Service) header(ctx context.Context, queries *messagingdb.Queries, viewer auth.Principal, conversationID string) (messagingdb.ConversationHeaderRow, error) {
	row, err := queries.ConversationHeader(ctx, messagingdb.ConversationHeaderParams{ViewerID: viewer.UserID, ConversationID: conversationID})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, errConversationNotFound
	}
	return row, err
}

// Thread opens a conversation, or one older page of it (with a cursor).
func (s *Service) Thread(ctx context.Context, viewer auth.Principal, conversationID, rawCursor string, limit int32) (Thread, error) {
	header, err := s.header(ctx, s.queries, viewer, conversationID)
	if err != nil {
		return Thread{}, err
	}
	params := messagingdb.MessagesPageParams{ConversationID: conversationID, RowLimit: limit + 1, ViewerID: &viewer.UserID}
	if rawCursor != "" {
		at, id, err := cursor.Decode(rawCursor)
		if err != nil {
			return Thread{}, errBadCursor
		}
		params.BeforeAt, params.BeforeID = at, id
	}
	rows, err := s.queries.MessagesPage(ctx, params)
	if err != nil {
		return Thread{}, err
	}
	thread := Thread{
		Conversation: Conversation{
			ID: header.ID, Kind: header.Kind, Title: header.Title, UnreadCount: header.UnreadCount, Muted: header.Muted, UpdatedAt: header.CreatedAt,
			With: person(header.OtherID, header.OtherFullName, header.OtherHandle, header.OtherAvatarUrl),
		},
		CanSend: !header.Closed, LastReadAt: header.LastReadAt,
	}
	rows, thread.NextCursor = pageOf(rows, limit)
	if thread.Messages, err = messages(rows); err != nil {
		return Thread{}, err
	}
	return thread, nil
}

// ---- messages ----

type SendInput struct {
	Body      string
	EventID   string
	ReplyToID string
	ClientID  string
}

func cleanBody(body string) (string, error) {
	body = strings.TrimSpace(body)
	if strings.ContainsRune(body, 0) || !utf8.ValidString(body) {
		return "", apierr.BadRequest("VALIDATION_FAILED", "That message has characters we can't keep.").WithDetails(map[string]string{"field": "body"})
	}
	if utf8.RuneCountInString(body) > maxBody {
		return "", apierr.BadRequest("VALIDATION_FAILED", "Messages can be up to 2,000 characters.").WithDetails(map[string]string{"field": "body"})
	}
	return body, nil
}

func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// Send posts a message. A retry with the same clientId returns the first
// message (repeated is true) without posting it again.
func (s *Service) Send(ctx context.Context, sender auth.Principal, conversationID string, in SendInput) (message Message, repeated bool, err error) {
	body, err := cleanBody(in.Body)
	if err != nil {
		return Message{}, false, err
	}
	if body == "" && in.EventID == "" {
		return Message{}, false, apierr.BadRequest("VALIDATION_FAILED", "Write something, or share an event.").WithDetails(map[string]string{"field": "body"})
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Message{}, false, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	result, err := queries.SendMessage(ctx, messagingdb.SendMessageParams{
		SenderID: sender.UserID, ConversationID: conversationID, Body: body, ClientID: in.ClientID,
		EventID: optional(in.EventID), ReplyToID: optional(in.ReplyToID),
	})
	if err != nil {
		return Message{}, false, err
	}
	switch {
	case !result.Member:
		return Message{}, false, errConversationNotFound
	case !result.Open:
		return Message{}, false, errClosed
	case !result.ReplyOk:
		return Message{}, false, apierr.BadRequest("REPLY_NOT_FOUND", "The message you're replying to isn't in this conversation.")
	case !result.EventOk:
		return Message{}, false, apierr.BadRequest("EVENT_NOT_FOUND", "Only published events can be shared.")
	case result.MessageID == "":
		// The client id is taken: by an identical retry that committed
		// while this one ran (its row only shows to a new statement), or by
		// a message in another conversation.
		earlier, err := queries.MessageByClientID(ctx, messagingdb.MessageByClientIDParams{SenderID: sender.UserID, ClientID: in.ClientID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Message{}, false, err
		}
		if err != nil || earlier.ConversationID != conversationID {
			return Message{}, false, apierr.Conflict("CLIENT_ID_REUSED", "That clientId was already used for a different message.")
		}
		result.MessageID, result.Repeated = earlier.ID, true
	}
	rows, err := queries.MessagesPage(ctx, messagingdb.MessagesPageParams{ConversationID: conversationID, MessageID: &result.MessageID, RowLimit: 1})
	if err != nil {
		return Message{}, false, err
	}
	if len(rows) != 1 {
		return Message{}, false, errors.New("messaging: the message just sent can't be read back")
	}
	if message, err = messageFrom(rows[0]); err != nil {
		return Message{}, false, err
	}
	if result.Repeated {
		return message, true, tx.Commit(ctx)
	}

	if err := s.announce(ctx, tx, message, result); err != nil {
		return Message{}, false, err
	}
	return message, false, tx.Commit(ctx)
}

// announce pushes to everyone else who hasn't muted the conversation and
// tells open apps: the message to those viewing the conversation, and the
// new last message and unread count to each member's list.
func (s *Service) announce(ctx context.Context, tx pgx.Tx, message Message, result messagingdb.SendMessageRow) error {
	senderName := "Someone"
	if message.Sender != nil {
		senderName = message.Sender.FullName
	}
	body := preview(message.Body)
	if body == "" && message.Event != nil {
		body = "Shared " + message.Event.Name
	}
	last := LastMessage{ID: message.ID, SenderID: &message.Sender.ID, Preview: preview(message.Body), HasEvent: message.Event != nil, CreatedAt: message.CreatedAt}

	pushes := make([]notify.Notification, 0, len(result.RecipientIds))
	events := []realtime.Event{{Topic: ConversationTopic(message.ConversationID), Type: "message.created", Data: message, From: message.Sender.ID}}
	events = append(events, realtime.Event{
		Topic: realtime.UserTopic(message.Sender.ID), Type: "conversation.updated",
		Data: map[string]any{"conversationId": message.ConversationID, "lastMessage": last, "unreadCount": 0},
	})
	for i, recipient := range result.RecipientIds {
		events = append(events, realtime.Event{
			Topic: realtime.UserTopic(recipient), Type: "conversation.updated",
			Data: map[string]any{"conversationId": message.ConversationID, "lastMessage": last, "unreadCount": result.RecipientUnread[i]},
		})
		if result.RecipientMuted[i] {
			continue
		}
		pushes = append(pushes, notify.Notification{
			UserID: recipient, ActorID: message.Sender.ID, Kind: notify.KindDirectMessage,
			Title: senderName, Body: body, Data: map[string]string{"conversationId": message.ConversationID},
		})
	}
	if _, err := s.notifier.Send(ctx, tx, pushes...); err != nil {
		return err
	}
	return s.publisher.Publish(ctx, tx, events...)
}

// Edit changes the words of your own message, while it still has words.
func (s *Service) Edit(ctx context.Context, sender auth.Principal, conversationID, messageID, body string) (Message, error) {
	body, err := cleanBody(body)
	if err != nil {
		return Message{}, err
	}
	if body == "" {
		return Message{}, apierr.BadRequest("VALIDATION_FAILED", "A message can't be edited to nothing. Unsend it instead.").WithDetails(map[string]string{"field": "body"})
	}
	return s.change(ctx, conversationID, ConversationTopic(conversationID), func(queries *messagingdb.Queries) error {
		_, err := queries.EditMessage(ctx, messagingdb.EditMessageParams{MessageID: messageID, ConversationID: conversationID, SenderID: sender.UserID, Body: body})
		return err
	}, messageID, "message.updated")
}

// Unsend clears your own message for everyone. It stays as a marker that
// something was said.
func (s *Service) Unsend(ctx context.Context, sender auth.Principal, conversationID, messageID string) (Message, error) {
	return s.change(ctx, conversationID, ConversationTopic(conversationID), func(queries *messagingdb.Queries) error {
		_, err := queries.UnsendMessage(ctx, messagingdb.UnsendMessageParams{MessageID: messageID, ConversationID: conversationID, SenderID: sender.UserID})
		return err
	}, messageID, "message.deleted")
}

func (s *Service) change(ctx context.Context, conversationID, topic string, apply func(*messagingdb.Queries) error, messageID, eventType string) (Message, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	if err := apply(queries); errors.Is(err, pgx.ErrNoRows) {
		return Message{}, errMessageNotFound
	} else if err != nil {
		return Message{}, err
	}
	rows, err := queries.MessagesPage(ctx, messagingdb.MessagesPageParams{ConversationID: conversationID, MessageID: &messageID, RowLimit: 1})
	if err != nil {
		return Message{}, err
	}
	if len(rows) != 1 {
		return Message{}, errMessageNotFound
	}
	message, err := messageFrom(rows[0])
	if err != nil {
		return Message{}, err
	}
	from := ""
	if message.Sender != nil {
		from = message.Sender.ID
	}
	if err := s.publisher.Publish(ctx, tx, realtime.Event{Topic: topic, Type: eventType, Data: message, From: from}); err != nil {
		return Message{}, err
	}
	return message, tx.Commit(ctx)
}

// Read marks the conversation read up to now, and tells the person's other
// devices so their badges agree.
func (s *Service) Read(ctx context.Context, viewer auth.Principal, conversationID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	readAt, err := s.queries.WithTx(tx).MarkConversationRead(ctx, messagingdb.MarkConversationReadParams{ConversationID: conversationID, UserID: viewer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errConversationNotFound
	}
	if err != nil {
		return err
	}
	if err := s.publisher.Publish(ctx, tx, realtime.Event{
		Topic: realtime.UserTopic(viewer.UserID), Type: "conversation.read",
		Data: map[string]any{"conversationId": conversationID, "unreadCount": 0, "lastReadAt": readAt},
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Mute stops pushes for a conversation; it still counts as unread.
func (s *Service) Mute(ctx context.Context, viewer auth.Principal, conversationID string, muted bool) error {
	n, err := s.queries.SetMuted(ctx, messagingdb.SetMutedParams{ConversationID: conversationID, UserID: viewer.UserID, Muted: muted})
	if err != nil {
		return err
	}
	if n == 0 {
		return errConversationNotFound
	}
	return nil
}

// pageOf trims a page fetched with one extra row and gives the cursor for
// the next one.
func pageOf(rows []messagingdb.MessagesPageRow, limit int32) ([]messagingdb.MessagesPageRow, *string) {
	if len(rows) <= int(limit) {
		return rows, nil
	}
	rows = rows[:limit]
	last := rows[len(rows)-1]
	next := cursor.Encode(last.CreatedAt, last.ID)
	return rows, &next
}
