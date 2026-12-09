package events

import (
	"context"
	"errors"
	"github.com/use-vera/backend/internal/notify"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
	"github.com/use-vera/backend/internal/events/eventsdb"
)

// Attendance answers whether someone went to an event: the id of a date of
// it they attended that has ended. Tickets and the door (milestones 3 and
// 4) provide it; until then nobody has attended anything, so nobody can rate.
type Attendance func(ctx context.Context, userID, eventID string) (dateID string, attended bool, err error)

func noAttendance(context.Context, string, string) (string, bool, error) { return "", false, nil }

// SetAttendance plugs in how attendance is known.
func (s *Service) SetAttendance(attendance Attendance) { s.attendance = attendance }

// Notifier tells people what happened, inside the change's transaction.
type Notifier interface {
	Send(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) (int, error)
}

// SetNotifier lets the service tell people they were added to an event's door team.
func (s *Service) SetNotifier(notifier Notifier) { s.notifier = notifier }

var errNotAttended = apierr.Forbidden("You can rate an event after you've been to it.")

type Review struct {
	Rating    int16     `json:"rating"`
	Review    string    `json:"review"`
	UpdatedAt time.Time `json:"updatedAt"`
	Person    *Person   `json:"person,omitempty"`
}

// Rate records what someone thought of an event they went to. Rating again
// replaces the earlier one.
func (s *Service) Rate(ctx context.Context, viewer auth.Principal, eventID string, rating int, review string) (Review, error) {
	if rating < 1 || rating > 5 {
		return Review{}, invalid("rating", "Rate from 1 to 5 stars.")
	}
	review = strings.TrimSpace(review)
	if utf8.RuneCountInString(review) > 600 || strings.ContainsRune(review, 0) {
		return Review{}, invalid("review", "A review can be up to 600 characters.")
	}
	dateID, attended, err := s.attendance(ctx, viewer.UserID, eventID)
	if err != nil {
		return Review{}, err
	}
	if !attended {
		return Review{}, errNotAttended
	}
	row, err := s.queries.RateEvent(ctx, eventsdb.RateEventParams{
		EventID: eventID, UserID: viewer.UserID, DateID: dateID, Rating: int16(rating), Review: review, // #nosec G115 -- 1..5
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// The date hasn't ended, the event is theirs, or it's a draft.
		return Review{}, errNotAttended
	}
	if err != nil {
		return Review{}, err
	}
	return Review{Rating: row.Rating, Review: row.Review, UpdatedAt: row.UpdatedAt}, nil
}

func (s *Service) DeleteRating(ctx context.Context, viewer auth.Principal, eventID string) error {
	_, err := s.queries.DeleteRating(ctx, eventsdb.DeleteRatingParams{EventID: eventID, UserID: viewer.UserID})
	return err
}

type ReviewPage struct {
	Items      []Review `json:"items"`
	NextCursor *string  `json:"nextCursor"`
}

func (s *Service) Reviews(ctx context.Context, eventID, rawCursor string, limit int32) (ReviewPage, error) {
	beforeAt, beforeID, err := cursor.Decode(rawCursor)
	if err != nil {
		return ReviewPage{}, err
	}
	rows, err := s.queries.ListReviews(ctx, eventsdb.ListReviewsParams{EventID: eventID, BeforeAt: beforeAt, BeforeID: beforeID, RowLimit: limit + 1})
	if err != nil {
		return ReviewPage{}, err
	}
	page := ReviewPage{Items: []Review{}}
	for i, row := range rows {
		if i == int(limit) {
			last := rows[i-1]
			next := cursor.Encode(last.UpdatedAt, last.UserID)
			page.NextCursor = &next
			break
		}
		page.Items = append(page.Items, Review{Rating: row.Rating, Review: row.Review, UpdatedAt: row.UpdatedAt,
			Person: &Person{ID: row.UserID, FullName: row.FullName, Handle: row.Handle, AvatarURL: row.AvatarUrl}})
	}
	return page, nil
}

// ---- reminders ----

// Reminder is when someone wants a push before each date they hold a
// ticket for. notify.SendReminders sends them.
type Reminder struct {
	Enabled        bool  `json:"enabled"`
	OffsetsMinutes []int `json:"offsetsMinutes"`
}

var defaultReminder = Reminder{Enabled: true, OffsetsMinutes: []int{1440, 180, 30}}

// SetReminder saves someone's reminder times for an event: 1 to 5 of them,
// from 5 minutes to 14 days before.
func (s *Service) SetReminder(ctx context.Context, viewer auth.Principal, eventID string, in Reminder) (Reminder, error) {
	offsets := []int32{}
	seen := map[int]bool{}
	for _, minutes := range in.OffsetsMinutes {
		if minutes < 5 || minutes > 14*24*60 {
			return Reminder{}, invalid("offsetsMinutes", "Remind from 5 minutes to 14 days before.")
		}
		if !seen[minutes] {
			seen[minutes] = true
			offsets = append(offsets, int32(minutes)) // #nosec G115 -- bounded above
		}
	}
	if len(offsets) == 0 || len(offsets) > 5 {
		return Reminder{}, invalid("offsetsMinutes", "Pick 1 to 5 reminder times.")
	}
	slices.Sort(offsets)
	slices.Reverse(offsets)
	row, err := s.queries.SetReminder(ctx, eventsdb.SetReminderParams{EventID: eventID, UserID: viewer.UserID, Enabled: in.Enabled, OffsetsMinutes: offsets})
	if errors.Is(err, pgx.ErrNoRows) {
		return Reminder{}, errNotFound
	}
	if err != nil {
		return Reminder{}, err
	}
	out := Reminder{Enabled: row.Enabled}
	for _, minutes := range row.OffsetsMinutes {
		out.OffsetsMinutes = append(out.OffsetsMinutes, int(minutes))
	}
	return out, nil
}
