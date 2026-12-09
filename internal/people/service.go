// Package people is how members see and relate to each other: public
// profiles, following, blocking and finding people.
package people

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/people/peopledb"
)

// Blocked either way looks exactly like someone who doesn't exist.
var errNotFound = apierr.New(404, "USER_NOT_FOUND", "We couldn't find that person.")

// Notifier tells people what happened, inside the change's transaction.
type Notifier interface {
	Send(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) (int, error)
}

type Service struct {
	pool     *pgxpool.Pool
	queries  *peopledb.Queries
	notifier Notifier
}

func NewService(pool *pgxpool.Pool, notifier Notifier) *Service {
	return &Service{pool: pool, queries: peopledb.New(pool), notifier: notifier}
}

// Card is a person as they appear in a list or search result.
type Card struct {
	ID        string  `json:"id"`
	FullName  string  `json:"fullName"`
	Handle    *string `json:"handle"`
	AvatarURL string  `json:"avatarUrl"`
	Title     string  `json:"title,omitempty"`
}

type Relationship struct {
	IsMe         bool `json:"isMe"`
	IsFollowing  bool `json:"isFollowing"`
	FollowsYou   bool `json:"followsYou"`
	BlockedByYou bool `json:"blockedByYou"`
}

type Mutuals struct {
	Count int32    `json:"count"`
	Names []string `json:"names"`
}

// Profile is someone's profile page: who they are, the events they host,
// and (when the viewer may see it) where they're going and have been.
type Profile struct {
	Person         Card         `json:"person"`
	Bio            string       `json:"bio"`
	City           string       `json:"city"`
	Scenes         []string     `json:"scenes"`
	Relationship   Relationship `json:"relationship"`
	FollowersCount int32        `json:"followersCount"`
	FollowingCount int32        `json:"followingCount"`
	Mutuals        Mutuals      `json:"mutuals"`
	// Hosting is their upcoming events, each at its next date.
	Hosting json.RawMessage `json:"hosting"`
	// Activity says whether this viewer may see where the person goes, and
	// whether the person shares it with followers at all. Going and BeenTo
	// are empty, and BeenToCount null, when it isn't visible.
	Activity struct {
		Visible     bool            `json:"visible"`
		Sharing     bool            `json:"sharing"`
		Going       json.RawMessage `json:"going"`
		BeenTo      json.RawMessage `json:"beenTo"`
		BeenToCount *int32          `json:"beenToCount"`
	} `json:"activity"`
}

// Ref is how a profile is asked for: by id (avatars, links) or by @handle.
type Ref struct {
	ID     string
	Handle string
}

func (s *Service) Profile(ctx context.Context, viewer auth.Principal, ref Ref) (Profile, error) {
	params := peopledb.GetProfileParams{ViewerID: viewer.UserID}
	if ref.ID != "" {
		params.ID = &ref.ID
	} else {
		params.Handle = &ref.Handle
	}
	row, err := s.queries.GetProfile(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, errNotFound
	}
	if err != nil {
		return Profile{}, err
	}

	isMe := row.ID == viewer.UserID
	profile := Profile{
		Person: Card{ID: row.ID, FullName: row.FullName, Handle: row.Handle, AvatarURL: row.AvatarUrl, Title: row.Title},
		Bio:    row.Bio, City: row.City, Scenes: nonNil(row.PreferredCategories),
		FollowersCount: row.FollowersCount, FollowingCount: row.FollowingCount,
		Relationship: Relationship{IsMe: isMe, IsFollowing: row.IsFollowing, FollowsYou: row.FollowsYou, BlockedByYou: row.BlockedByYou},
		Mutuals:      Mutuals{Names: []string{}},
	}
	if !isMe {
		profile.Mutuals = Mutuals{Count: row.MutualCount, Names: nonNil(row.MutualNames)}
	}
	// Followers see where someone goes only while that person shares it.
	// Blocking them hides it too: you see enough to unblock, nothing more.
	profile.Activity.Sharing = row.ShareActivity
	profile.Activity.Visible = isMe || (row.ShareActivity && row.IsFollowing && !row.BlockedByYou)
	profile.Hosting, profile.Activity.Going, profile.Activity.BeenTo = row.Hosting, row.Going, row.BeenTo
	if profile.Activity.Visible {
		count := row.BeenToCount
		profile.Activity.BeenToCount = &count
	}
	return profile, nil
}

type FollowState struct {
	IsFollowing    bool  `json:"isFollowing"`
	FollowersCount int32 `json:"followersCount"`
	FollowingCount int32 `json:"followingCount"`
}

func (s *Service) Follow(ctx context.Context, viewer auth.Principal, targetID string) (FollowState, error) {
	if targetID == viewer.UserID {
		return FollowState{}, apierr.BadRequest("FOLLOW_SELF", "You can't follow yourself.")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return FollowState{}, err
	}
	defer tx.Rollback(ctx)
	followers, err := s.queries.WithTx(tx).Follow(ctx, peopledb.FollowParams{ViewerID: viewer.UserID, TargetID: targetID})
	if err != nil {
		return FollowState{}, err
	}
	if len(followers) == 1 {
		// Following, unfollowing and following again tells them once.
		if _, err := s.notifier.Send(ctx, tx, notify.Notification{
			UserID: targetID, ActorID: viewer.UserID, Kind: notify.KindFollowed,
			Title: followers[0], Body: "started following you.",
			Data:      map[string]string{"userId": viewer.UserID},
			DedupeKey: "follow:" + viewer.UserID,
		}); err != nil {
			return FollowState{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return FollowState{}, err
	}
	return s.followState(ctx, viewer, targetID)
}

func (s *Service) Unfollow(ctx context.Context, viewer auth.Principal, targetID string) (FollowState, error) {
	if _, err := s.queries.Unfollow(ctx, peopledb.UnfollowParams{ViewerID: viewer.UserID, TargetID: targetID}); err != nil {
		return FollowState{}, err
	}
	return s.followState(ctx, viewer, targetID)
}

func (s *Service) followState(ctx context.Context, viewer auth.Principal, targetID string) (FollowState, error) {
	row, err := s.queries.FollowState(ctx, peopledb.FollowStateParams{ViewerID: viewer.UserID, TargetID: targetID})
	if errors.Is(err, pgx.ErrNoRows) {
		return FollowState{}, errNotFound
	}
	if err != nil {
		return FollowState{}, err
	}
	return FollowState{IsFollowing: row.IsFollowing, FollowersCount: row.FollowersCount, FollowingCount: row.FollowingCount}, nil
}

// Block keeps two people apart: following ends both ways, and the blocked
// person can no longer find or open the blocker. They aren't told.
func (s *Service) Block(ctx context.Context, viewer auth.Principal, targetID string) error {
	if targetID == viewer.UserID {
		return apierr.BadRequest("BLOCK_SELF", "You can't block yourself.")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	found, err := s.queries.WithTx(tx).Block(ctx, peopledb.BlockParams{ViewerID: viewer.UserID, TargetID: targetID})
	if err != nil {
		return err
	}
	if !found {
		return errNotFound
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: viewer.UserID, Action: "user.blocked", SubjectType: "user", SubjectID: targetID,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) Unblock(ctx context.Context, viewer auth.Principal, targetID string) error {
	return s.queries.Unblock(ctx, peopledb.UnblockParams{ViewerID: viewer.UserID, TargetID: targetID})
}

type BlockedPerson struct {
	Card
	BlockedAt time.Time `json:"blockedAt"`
}

// SuggestedHost is someone worth following for a person who's new.
type SuggestedHost struct {
	Card
	FollowersCount      int32  `json:"followersCount"`
	UpcomingEventsCount int32  `json:"upcomingEventsCount"`
	Reason              string `json:"reason"`
}

// Suggested lists hosts with events still to come, those in the viewer's
// city first, then the most followed. One query.
func (s *Service) Suggested(ctx context.Context, viewer auth.Principal, limit int32) ([]SuggestedHost, error) {
	rows, err := s.queries.SuggestedHosts(ctx, peopledb.SuggestedHostsParams{ViewerID: viewer.UserID, RowLimit: limit})
	if err != nil {
		return nil, err
	}
	hosts := make([]SuggestedHost, 0, len(rows))
	for _, row := range rows {
		reason := "Popular on Vera"
		if row.InMyCity {
			reason = "Hosting near you"
		}
		hosts = append(hosts, SuggestedHost{
			Card:           Card{ID: row.ID, FullName: row.FullName, Handle: row.Handle, AvatarURL: row.AvatarUrl},
			FollowersCount: row.FollowersCount, UpcomingEventsCount: row.UpcomingEvents, Reason: reason,
		})
	}
	return hosts, nil
}

func (s *Service) Blocked(ctx context.Context, viewer auth.Principal) ([]BlockedPerson, error) {
	rows, err := s.queries.ListBlocked(ctx, viewer.UserID)
	if err != nil {
		return nil, err
	}
	people := make([]BlockedPerson, 0, len(rows))
	for _, row := range rows {
		people = append(people, BlockedPerson{
			Card:      Card{ID: row.ID, FullName: row.FullName, Handle: row.Handle, AvatarURL: row.AvatarUrl},
			BlockedAt: row.BlockedAt,
		})
	}
	return people, nil
}

// ---- followers and following ----

type Connection struct {
	Card
	ViewerFollows bool `json:"viewerFollows"`
}

type ConnectionPage struct {
	Items      []Connection `json:"items"`
	NextCursor *string      `json:"nextCursor"`
}

type ConnectionQuery struct {
	UserID string
	Search string
	Cursor string
	Limit  int32
}

// escapeLike makes LIKE's wildcards in a search term match literally.
func escapeLike(term string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(term)
}

func likePattern(term string) string { return "%" + escapeLike(term) + "%" }

func (s *Service) Followers(ctx context.Context, viewer auth.Principal, query ConnectionQuery) (ConnectionPage, error) {
	return s.connections(ctx, viewer, query, true)
}

func (s *Service) Following(ctx context.Context, viewer auth.Principal, query ConnectionQuery) (ConnectionPage, error) {
	return s.connections(ctx, viewer, query, false)
}

func (s *Service) connections(ctx context.Context, viewer auth.Principal, query ConnectionQuery, followers bool) (ConnectionPage, error) {
	beforeAt, beforeID, err := cursor.Decode(query.Cursor)
	if err != nil {
		return ConnectionPage{}, err
	}
	visible, err := s.queries.VisibleTo(ctx, peopledb.VisibleToParams{ID: query.UserID, ViewerID: viewer.UserID})
	if err != nil {
		return ConnectionPage{}, err
	}
	if !visible {
		return ConnectionPage{}, errNotFound
	}

	var pattern *string
	if query.Search != "" {
		value := likePattern(query.Search)
		pattern = &value
	}
	// One extra row says whether there is another page.
	limit := query.Limit + 1

	var cards []Connection
	var lastAt time.Time
	if followers {
		rows, err := s.queries.ListFollowers(ctx, peopledb.ListFollowersParams{
			ViewerID: viewer.UserID, UserID: query.UserID, BeforeAt: beforeAt, BeforeID: beforeID, Pattern: pattern, RowLimit: limit,
		})
		if err != nil {
			return ConnectionPage{}, err
		}
		for _, row := range rows {
			cards = append(cards, Connection{Card: Card{ID: row.ID, FullName: row.FullName, Handle: row.Handle, AvatarURL: row.AvatarUrl, Title: row.Title}, ViewerFollows: row.ViewerFollows})
			if len(cards) == int(query.Limit) {
				lastAt = row.FollowedAt
			}
		}
	} else {
		rows, err := s.queries.ListFollowing(ctx, peopledb.ListFollowingParams{
			ViewerID: viewer.UserID, UserID: query.UserID, BeforeAt: beforeAt, BeforeID: beforeID, Pattern: pattern, RowLimit: limit,
		})
		if err != nil {
			return ConnectionPage{}, err
		}
		for _, row := range rows {
			cards = append(cards, Connection{Card: Card{ID: row.ID, FullName: row.FullName, Handle: row.Handle, AvatarURL: row.AvatarUrl, Title: row.Title}, ViewerFollows: row.ViewerFollows})
			if len(cards) == int(query.Limit) {
				lastAt = row.FollowedAt
			}
		}
	}

	page := ConnectionPage{Items: cards}
	if len(cards) > int(query.Limit) {
		page.Items = cards[:query.Limit]
		next := cursor.Encode(lastAt, page.Items[len(page.Items)-1].ID)
		page.NextCursor = &next
	}
	if page.Items == nil {
		page.Items = []Connection{}
	}
	return page, nil
}

// ---- search ----

// Search finds people by name or handle, leaving out the viewer, deleted
// accounts and anyone blocked either way. Email is never searched.
func (s *Service) Search(ctx context.Context, viewer auth.Principal, term string, limit int32) ([]Card, error) {
	term = strings.TrimPrefix(strings.TrimSpace(term), "@")
	if len([]rune(term)) < 2 {
		return []Card{}, nil
	}
	rows, err := s.queries.SearchPeople(ctx, peopledb.SearchPeopleParams{
		ViewerID: viewer.UserID, Pattern: likePattern(term), Term: term,
		Prefix: escapeLike(term) + "%", RowLimit: limit,
	})
	if err != nil {
		return nil, err
	}
	cards := make([]Card, 0, len(rows))
	for _, row := range rows {
		cards = append(cards, Card{ID: row.ID, FullName: row.FullName, Handle: row.Handle, AvatarURL: row.AvatarUrl, Title: row.Title})
	}
	return cards, nil
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
