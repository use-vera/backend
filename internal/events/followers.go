package events

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/events/eventsdb"
	"github.com/use-vera/backend/internal/notify"
)

// A run stops here so one busy minute can't hold up the worker; the next
// run carries on.
const maxAnnouncedPerRun = 50

// TellFollowers tells everyone following a host about each event they've
// just published. The worker runs it every minute, so publishing never waits
// on a big following. Each event is told once, even if it's taken down and
// put back.
func (s *Service) TellFollowers(ctx context.Context) (int, error) {
	if s.notifier == nil {
		return 0, nil
	}
	told := 0
	for range maxAnnouncedPerRun {
		sent, found, err := s.announceOne(ctx)
		if err != nil {
			return told, err
		}
		if !found {
			break
		}
		told += sent
	}
	return told, nil
}

func (s *Service) announceOne(ctx context.Context) (sent int, found bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	event, err := queries.ClaimEventToAnnounce(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	followers, err := queries.HostFollowers(ctx, event.OrganizerID)
	if err != nil {
		return 0, true, err
	}
	notifications := make([]notify.Notification, 0, len(followers))
	for _, follower := range followers {
		notifications = append(notifications, notify.Notification{
			UserID: follower, ActorID: event.OrganizerID, EventID: event.ID, Kind: notify.KindHostPublished,
			Title: event.HostName + " has a new event", Body: announcement(event),
			Data: map[string]string{"eventId": event.ID},
		})
	}
	if sent, err = s.notifier.Send(ctx, tx, notifications...); err != nil {
		return 0, true, err
	}
	return sent, true, tx.Commit(ctx)
}

// announcement reads "Afrobeats Rooftop, Sat 26 Dec, 8:00pm in Lagos."
func announcement(event eventsdb.ClaimEventToAnnounceRow) string {
	zone, err := time.LoadLocation(event.Timezone)
	if err != nil {
		zone = time.UTC
	}
	body := event.Name + ", " + event.NextStartsAt.In(zone).Format("Mon 2 Jan, 3:04pm")
	if event.City != "" {
		body += " in " + event.City
	}
	return body + "."
}
