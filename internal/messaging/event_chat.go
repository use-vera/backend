package messaging

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
	"github.com/use-vera/backend/internal/messaging/messagingdb"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/realtime"
)

// An event's chat is open to its host, its door staff, and everyone
// holding a valid or used ticket; a draft's chat only to its host. Anyone
// else finds no chat at all.
var errEventChatNotFound = apierr.New(404, "EVENT_CHAT_NOT_FOUND", "That chat doesn't exist, or you need a ticket to join it.")

// EventTopic is where an event's chat (and later its feed) is published.
func EventTopic(eventID string) string { return "event:" + eventID }

const (
	// People one message may mention by name.
	maxMentions = 10
	// How long each person is spared further mention pushes from one sender.
	mentionQuietFor = 10 * time.Minute
)

// MayFollowEvent is the realtime authorizer for event topics.
func (s *Service) MayFollowEvent(ctx context.Context, userID, eventID string) (bool, error) {
	access, err := s.queries.EventChatAccess(ctx, messagingdb.EventChatAccessParams{ViewerID: userID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return access.Allowed, err
}

type EventSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type EventChat struct {
	Event              EventSummary `json:"event"`
	ConversationID     *string      `json:"conversationId"`
	CanMentionEveryone bool         `json:"canMentionEveryone"`
	Messages           []Message    `json:"messages"`
	NextCursor         *string      `json:"nextCursor"`
}

func (s *Service) eventAccess(ctx context.Context, queries *messagingdb.Queries, viewer auth.Principal, eventID string) (messagingdb.EventChatAccessRow, error) {
	access, err := queries.EventChatAccess(ctx, messagingdb.EventChatAccessParams{ViewerID: viewer.UserID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !access.Allowed) {
		return access, errEventChatNotFound
	}
	return access, err
}

// EventChat opens an event's chat, or one older page of it.
func (s *Service) EventChat(ctx context.Context, viewer auth.Principal, eventID, rawCursor string, limit int32) (EventChat, error) {
	access, err := s.eventAccess(ctx, s.queries, viewer, eventID)
	if err != nil {
		return EventChat{}, err
	}
	chat := EventChat{
		Event: EventSummary{ID: access.ID, Name: access.Name}, ConversationID: access.ConversationID,
		CanMentionEveryone: access.IsHost, Messages: []Message{},
	}
	if access.ConversationID == nil {
		return chat, nil // nothing said yet
	}
	params := messagingdb.MessagesPageParams{ConversationID: *access.ConversationID, RowLimit: limit + 1, ViewerID: &viewer.UserID}
	if rawCursor != "" {
		at, id, err := cursor.Decode(rawCursor)
		if err != nil {
			return EventChat{}, errBadCursor
		}
		params.BeforeAt, params.BeforeID = at, id
	}
	rows, err := s.queries.MessagesPage(ctx, params)
	if err != nil {
		return EventChat{}, err
	}
	rows, chat.NextCursor = pageOf(rows, limit)
	if chat.Messages, err = messages(rows); err != nil {
		return EventChat{}, err
	}
	return chat, nil
}

type EventSendInput struct {
	Body             string
	ReplyToID        string
	ClientID         string
	Mentions         []string
	MentionsEveryone bool
}

// SendEvent posts to an event's chat. Mentioned people who can read the
// chat are told (in their inbox, with a push unless they turned event
// chat off); "everyone" tells the whole chat, and only the host may use it.
func (s *Service) SendEvent(ctx context.Context, sender auth.Principal, eventID string, in EventSendInput) (Message, bool, error) {
	body, err := cleanBody(in.Body)
	if err != nil {
		return Message{}, false, err
	}
	if body == "" {
		return Message{}, false, apierr.BadRequest("VALIDATION_FAILED", "Write something.").WithDetails(map[string]string{"field": "body"})
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Message{}, false, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	result, err := queries.SendEventMessage(ctx, messagingdb.SendEventMessageParams{
		EventID: eventID, SenderID: sender.UserID, Body: body, ReplyToID: optional(in.ReplyToID),
		ClientID: in.ClientID, Mentions: in.Mentions, MentionsEveryone: in.MentionsEveryone,
	})
	if err != nil {
		return Message{}, false, err
	}
	switch {
	case !result.Allowed:
		return Message{}, false, errEventChatNotFound
	case !result.EveryoneOk:
		return Message{}, false, apierr.New(403, "MENTION_NOT_ALLOWED", "Only the host can mention everyone.")
	case !result.ReplyOk:
		return Message{}, false, apierr.BadRequest("REPLY_NOT_FOUND", "The message you're replying to isn't in this chat.")
	case result.MessageID == "":
		earlier, err := queries.MessageByClientID(ctx, messagingdb.MessageByClientIDParams{SenderID: sender.UserID, ClientID: in.ClientID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Message{}, false, err
		}
		if err != nil || earlier.ConversationID != result.ConversationID {
			return Message{}, false, apierr.Conflict("CLIENT_ID_REUSED", "That clientId was already used for a different message.")
		}
		result.MessageID, result.Repeated = earlier.ID, true
	}
	rows, err := queries.MessagesPage(ctx, messagingdb.MessagesPageParams{ConversationID: result.ConversationID, MessageID: &result.MessageID, RowLimit: 1})
	if err != nil {
		return Message{}, false, err
	}
	if len(rows) != 1 {
		return Message{}, false, errors.New("messaging: the event message just sent can't be read back")
	}
	message, err := messageFrom(rows[0])
	if err != nil {
		return Message{}, false, err
	}
	if result.Repeated {
		return message, true, tx.Commit(ctx)
	}

	recipients := result.MentionedIds
	if in.MentionsEveryone {
		if recipients, err = queries.EventChatAudience(ctx, messagingdb.EventChatAudienceParams{EventID: eventID, ExceptID: sender.UserID}); err != nil {
			return Message{}, false, err
		}
	}
	if len(recipients) > 0 {
		// Each person hears about one sender's mentions at most once every
		// ten minutes, so mentioning people over and over can't flood them.
		// "Everyone" is the host's and has its own limit.
		dedupe := fmt.Sprintf("mention:%s:%s:%d", eventID, sender.UserID, time.Now().Unix()/int64(mentionQuietFor.Seconds()))
		if in.MentionsEveryone {
			dedupe = "mention:" + message.ID
		}
		notifications := make([]notify.Notification, 0, len(recipients))
		for _, userID := range recipients {
			notifications = append(notifications, notify.Notification{
				UserID: userID, ActorID: sender.UserID, EventID: eventID, Kind: notify.KindEventChatMention,
				Title: result.EventName, Body: message.Sender.FullName + ": " + preview(message.Body),
				Data: map[string]string{"messageId": message.ID}, DedupeKey: dedupe,
			})
		}
		if _, err := s.notifier.Send(ctx, tx, notifications...); err != nil {
			return Message{}, false, err
		}
	}
	if err := s.publisher.Publish(ctx, tx, realtime.Event{Topic: EventTopic(eventID), Type: "chat.message.created", Data: message, From: sender.UserID}); err != nil {
		return Message{}, false, err
	}
	return message, false, tx.Commit(ctx)
}

// EditEvent and UnsendEvent change your own message in an event's chat.
func (s *Service) EditEvent(ctx context.Context, sender auth.Principal, eventID, messageID, body string) (Message, error) {
	body, err := cleanBody(body)
	if err != nil {
		return Message{}, err
	}
	if body == "" {
		return Message{}, apierr.BadRequest("VALIDATION_FAILED", "A message can't be edited to nothing. Unsend it instead.").WithDetails(map[string]string{"field": "body"})
	}
	conversationID, err := s.eventConversation(ctx, sender, eventID)
	if err != nil {
		return Message{}, err
	}
	return s.change(ctx, conversationID, EventTopic(eventID), func(queries *messagingdb.Queries) error {
		_, err := queries.EditMessage(ctx, messagingdb.EditMessageParams{MessageID: messageID, ConversationID: conversationID, SenderID: sender.UserID, Body: body})
		return err
	}, messageID, "chat.message.updated")
}

func (s *Service) UnsendEvent(ctx context.Context, sender auth.Principal, eventID, messageID string) (Message, error) {
	conversationID, err := s.eventConversation(ctx, sender, eventID)
	if err != nil {
		return Message{}, err
	}
	return s.change(ctx, conversationID, EventTopic(eventID), func(queries *messagingdb.Queries) error {
		_, err := queries.UnsendMessage(ctx, messagingdb.UnsendMessageParams{MessageID: messageID, ConversationID: conversationID, SenderID: sender.UserID})
		return err
	}, messageID, "chat.message.deleted")
}

// eventConversation is an event's chat, for someone who can still read it.
// Losing your ticket means you can no longer change what you wrote there.
func (s *Service) eventConversation(ctx context.Context, viewer auth.Principal, eventID string) (string, error) {
	access, err := s.eventAccess(ctx, s.queries, viewer, eventID)
	if err != nil {
		return "", err
	}
	if access.ConversationID == nil {
		return "", errMessageNotFound
	}
	return *access.ConversationID, nil
}

// MentionCandidates are people in an event's chat matching a search, for
// the @ picker.
func (s *Service) MentionCandidates(ctx context.Context, viewer auth.Principal, eventID, search string) ([]Person, bool, error) {
	access, err := s.eventAccess(ctx, s.queries, viewer, eventID)
	if err != nil {
		return nil, false, err
	}
	rows, err := s.queries.EventMentionCandidates(ctx, messagingdb.EventMentionCandidatesParams{ViewerID: viewer.UserID, EventID: eventID, Search: escapeLike(search)})
	if err != nil {
		return nil, false, err
	}
	people := make([]Person, 0, len(rows))
	for _, row := range rows {
		people = append(people, Person{ID: row.ID, FullName: row.FullName, Handle: row.Handle, AvatarURL: row.AvatarUrl})
	}
	return people, access.IsHost, nil
}

type EventChatItem struct {
	Event          EventSummary `json:"event"`
	ImageURL       string       `json:"imageUrl"`
	StartsAt       time.Time    `json:"startsAt"`
	EndsAt         time.Time    `json:"endsAt"`
	ConversationID *string      `json:"conversationId"`
	LastMessage    *struct {
		LastMessage
		SenderName *string `json:"senderName"`
	} `json:"lastMessage"`
}

// MyEventChats lists the event chats someone can open, busiest first.
func (s *Service) MyEventChats(ctx context.Context, viewer auth.Principal) ([]EventChatItem, error) {
	rows, err := s.queries.MyEventChats(ctx, viewer.UserID)
	if err != nil {
		return nil, err
	}
	items := make([]EventChatItem, 0, len(rows))
	for _, row := range rows {
		item := EventChatItem{
			Event: EventSummary{ID: row.EventID, Name: row.Name}, ImageURL: row.ImageUrl,
			StartsAt: row.StartsAt, EndsAt: row.EndsAt, ConversationID: row.ConversationID,
		}
		if row.LastMessageID != nil && row.LastAt != nil {
			item.LastMessage = &struct {
				LastMessage
				SenderName *string `json:"senderName"`
			}{
				LastMessage: LastMessage{ID: *row.LastMessageID, SenderID: row.LastSenderID, Preview: preview(row.LastBody), Deleted: row.LastDeletedAt != nil, CreatedAt: *row.LastAt},
				SenderName:  row.LastSenderName,
			}
		}
		items = append(items, item)
	}
	return items, nil
}
