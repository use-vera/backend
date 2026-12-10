// Package feed is an event's feed: posts with words and up to six photos
// or videos, likes and comments, from the event's last 14 days. Anyone
// signed in can read a published event's feed; the people taking part (its
// host, door staff and ticket holders) post, like and comment.
package feed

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
	"github.com/use-vera/backend/internal/feed/feeddb"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/realtime"
	"github.com/use-vera/backend/internal/uploads"
)

const (
	maxCaption = 800
	maxComment = 500
	maxMedia   = 6
)

var (
	errEventNotFound   = apierr.New(404, "EVENT_NOT_FOUND", "That event doesn't exist.")
	errPostNotFound    = apierr.New(404, "POST_NOT_FOUND", "That post doesn't exist, or has gone.")
	errCommentNotFound = apierr.New(404, "COMMENT_NOT_FOUND", "That comment doesn't exist, or isn't yours to remove.")
	errNotInsider      = apierr.New(403, "TICKET_REQUIRED", "Get a ticket to post, like or comment.")
	errBadCursor       = apierr.BadRequest("VALIDATION_FAILED", "That page link isn't valid.")
)

type Notifier interface {
	Send(ctx context.Context, tx pgx.Tx, notifications ...notify.Notification) (int, error)
}

type Publisher interface {
	Publish(ctx context.Context, tx pgx.Tx, events ...realtime.Event) error
}

// Uploads checks and claims the files a post uses.
type Uploads interface {
	Check(ctx context.Context, owner auth.Principal, purpose uploads.Purpose, ids []string) ([]uploads.Media, error)
	Claim(ctx context.Context, tx pgx.Tx, owner auth.Principal, media []uploads.Media) error
}

type Service struct {
	pool      *pgxpool.Pool
	queries   *feeddb.Queries
	uploads   Uploads
	notifier  Notifier
	publisher Publisher
}

func NewService(pool *pgxpool.Pool, uploads Uploads, notifier Notifier, publisher Publisher) *Service {
	return &Service{pool: pool, queries: feeddb.New(pool), uploads: uploads, notifier: notifier, publisher: publisher}
}

// The feed shares its socket topic with the event's chat.
func eventTopic(eventID string) string { return "event:" + eventID }

// ---- shapes ----

type Person struct {
	ID        string  `json:"id"`
	FullName  string  `json:"fullName"`
	Handle    *string `json:"handle"`
	AvatarURL string  `json:"avatarUrl"`
}

type Media struct {
	Kind       string `json:"kind"`
	URL        string `json:"url"`
	Width      *int32 `json:"width"`
	Height     *int32 `json:"height"`
	DurationMs *int32 `json:"durationMs"`
}

type Post struct {
	ID           string     `json:"id"`
	EventID      string     `json:"eventId"`
	EventName    string     `json:"eventName"`
	Author       *Person    `json:"author"`
	Caption      string     `json:"caption"`
	Media        []Media    `json:"media"`
	LikeCount    int32      `json:"likeCount"`
	CommentCount int32      `json:"commentCount"`
	LikedByMe    bool       `json:"likedByMe"`
	CreatedAt    time.Time  `json:"createdAt"`
	EditedAt     *time.Time `json:"editedAt"`
	// Posts go 14 days after they're made.
	ExpiresAt time.Time `json:"expiresAt"`
}

const keepFor = 14 * 24 * time.Hour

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

func postFrom(row feeddb.FeedPostsRow) (Post, error) {
	post := Post{
		ID: row.ID, EventID: row.EventID, EventName: row.EventName, Caption: row.Caption, LikeCount: row.LikeCount, CommentCount: row.CommentCount,
		LikedByMe: row.Liked, CreatedAt: row.CreatedAt, EditedAt: row.EditedAt, ExpiresAt: row.CreatedAt.Add(keepFor),
		Author: person(row.AuthorID, row.AuthorFullName, row.AuthorHandle, row.AuthorAvatarUrl),
	}
	if err := json.Unmarshal(row.Media, &post.Media); err != nil {
		return Post{}, fmt.Errorf("feed: reading media of %s: %w", row.ID, err)
	}
	return post, nil
}

func cleanText(text string, max int, field string) (string, error) {
	text = strings.TrimSpace(text)
	if strings.ContainsRune(text, 0) || !utf8.ValidString(text) {
		return "", apierr.BadRequest("VALIDATION_FAILED", "That text has characters we can't keep.").WithDetails(map[string]string{"field": field})
	}
	if utf8.RuneCountInString(text) > max {
		return "", apierr.BadRequest("VALIDATION_FAILED", fmt.Sprintf("Up to %d characters.", max)).WithDetails(map[string]string{"field": field})
	}
	return text, nil
}

// ---- reading ----

type Page struct {
	CanPost    bool    `json:"canPost"`
	Posts      []Post  `json:"posts"`
	NextCursor *string `json:"nextCursor"`
}

// Feed is one page of an event's feed, newest first.
func (s *Service) Feed(ctx context.Context, viewer auth.Principal, eventID, rawCursor string, limit int32) (Page, error) {
	access, err := s.queries.FeedAccess(ctx, feeddb.FeedAccessParams{ViewerID: viewer.UserID, EventID: eventID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !access.CanView) {
		return Page{}, errEventNotFound
	}
	if err != nil {
		return Page{}, err
	}
	params := feeddb.FeedPostsParams{ViewerID: viewer.UserID, EventID: &eventID, RowLimit: limit + 1}
	if rawCursor != "" {
		at, id, err := cursor.Decode(rawCursor)
		if err != nil {
			return Page{}, errBadCursor
		}
		params.BeforeAt, params.BeforeID = at, id
	}
	rows, err := s.queries.FeedPosts(ctx, params)
	if err != nil {
		return Page{}, err
	}
	page := Page{CanPost: access.CanPost, Posts: make([]Post, 0, len(rows))}
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next := cursor.Encode(last.CreatedAt, last.ID)
		page.NextCursor = &next
	}
	for _, row := range rows {
		post, err := postFrom(row)
		if err != nil {
			return Page{}, err
		}
		page.Posts = append(page.Posts, post)
	}
	return page, nil
}

// PeoplePosts is a page of posts across events: someone's own, or the
// ones on the events they host.
type PeoplePosts struct {
	Posts      []Post  `json:"posts"`
	NextCursor *string `json:"nextCursor"`
}

// PersonPosts lists what a person posted (hosted false) or what was posted
// on the events they host (hosted true), on events the viewer can see.
func (s *Service) PersonPosts(ctx context.Context, viewer auth.Principal, personID string, hosted bool, rawCursor string, limit int32) (PeoplePosts, error) {
	params := feeddb.PersonPostsParams{ViewerID: viewer.UserID, PersonID: personID, Hosted: hosted, RowLimit: limit + 1}
	if rawCursor != "" {
		at, id, err := cursor.Decode(rawCursor)
		if err != nil {
			return PeoplePosts{}, errBadCursor
		}
		params.BeforeAt, params.BeforeID = at, id
	}
	rows, err := s.queries.PersonPosts(ctx, params)
	if err != nil {
		return PeoplePosts{}, err
	}
	page := PeoplePosts{Posts: make([]Post, 0, len(rows))}
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next := cursor.Encode(last.CreatedAt, last.ID)
		page.NextCursor = &next
	}
	for _, row := range rows {
		post, err := postFrom(feeddb.FeedPostsRow(row))
		if err != nil {
			return PeoplePosts{}, err
		}
		page.Posts = append(page.Posts, post)
	}
	return page, nil
}

func (s *Service) post(ctx context.Context, queries *feeddb.Queries, viewer auth.Principal, postID string) (Post, error) {
	rows, err := queries.FeedPosts(ctx, feeddb.FeedPostsParams{ViewerID: viewer.UserID, PostID: &postID, RowLimit: 1})
	if err != nil {
		return Post{}, err
	}
	if len(rows) == 0 {
		return Post{}, errPostNotFound
	}
	return postFrom(rows[0])
}

// Post is one post, as on the feed.
func (s *Service) Post(ctx context.Context, viewer auth.Principal, postID string) (Post, error) {
	return s.post(ctx, s.queries, viewer, postID)
}

// ---- posting ----

type PostInput struct {
	Caption   string
	UploadIDs []string
	ClientID  string
}

// Create posts to an event's feed. The files were uploaded first; they're
// checked (with Cloudinary) before the post is written, and claimed in the
// same transaction, so a file goes in one post only.
func (s *Service) Create(ctx context.Context, author auth.Principal, eventID string, in PostInput) (Post, bool, error) {
	caption, err := cleanText(in.Caption, maxCaption, "caption")
	if err != nil {
		return Post{}, false, err
	}
	if len(in.UploadIDs) > maxMedia {
		return Post{}, false, apierr.BadRequest("VALIDATION_FAILED", "A post can have up to 6 photos or videos.").WithDetails(map[string]string{"field": "uploadIds"})
	}
	seen := map[string]bool{}
	for _, id := range in.UploadIDs {
		if seen[id] {
			return Post{}, false, apierr.BadRequest("VALIDATION_FAILED", "The same file is in the post twice.").WithDetails(map[string]string{"field": "uploadIds"})
		}
		seen[id] = true
	}
	if caption == "" && len(in.UploadIDs) == 0 {
		return Post{}, false, apierr.BadRequest("VALIDATION_FAILED", "Write something, or add a photo or video.").WithDetails(map[string]string{"field": "caption"})
	}

	// Before checking files with Cloudinary, make sure the person may post
	// here at all, and that this isn't a retry of a post already made.
	access, err := s.queries.FeedAccess(ctx, feeddb.FeedAccessParams{ViewerID: author.UserID, EventID: eventID, ClientID: in.ClientID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !access.CanView) {
		return Post{}, false, errEventNotFound
	}
	if err != nil {
		return Post{}, false, err
	}
	if !access.CanPost {
		return Post{}, false, errNotInsider
	}
	if access.EarlierPostID != "" {
		// A retry: return the post already made, without checking or
		// claiming its files again.
		post, err := s.post(ctx, s.queries, author, access.EarlierPostID)
		return post, err == nil, err
	}
	media, err := s.uploads.Check(ctx, author, uploads.PurposePostMedia, in.UploadIDs)
	if err != nil {
		return Post{}, false, err
	}

	type mediaRow struct {
		Position   int    `json:"position"`
		UploadID   string `json:"upload_id"`
		Kind       string `json:"kind"`
		URL        string `json:"url"`
		Width      *int32 `json:"width"`
		Height     *int32 `json:"height"`
		DurationMs *int32 `json:"duration_ms"`
	}
	rows := make([]mediaRow, 0, len(media))
	for i, m := range media {
		rows = append(rows, mediaRow{Position: i, UploadID: m.UploadID, Kind: m.Kind, URL: m.URL, Width: m.Width, Height: m.Height, DurationMs: m.DurationMs})
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return Post{}, false, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Post{}, false, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	result, err := queries.CreatePost(ctx, feeddb.CreatePostParams{EventID: eventID, AuthorID: author.UserID, Caption: caption, ClientID: in.ClientID, Media: encoded})
	if err != nil {
		return Post{}, false, err
	}
	switch {
	case !result.Allowed:
		return Post{}, false, errNotInsider // lost their ticket since the check above
	case result.PostID == "":
		return Post{}, false, apierr.Conflict("CLIENT_ID_REUSED", "That clientId was already used for a different post.")
	}
	if !result.Repeated {
		if err := s.uploads.Claim(ctx, tx, author, media); err != nil {
			return Post{}, false, err
		}
	}
	post, err := s.post(ctx, queries, author, result.PostID)
	if err != nil {
		return Post{}, false, err
	}
	if !result.Repeated {
		if err := s.publisher.Publish(ctx, tx, realtime.Event{Topic: eventTopic(eventID), Type: "feed.post.created", Data: post, From: author.UserID}); err != nil {
			return Post{}, false, err
		}
	}
	return post, result.Repeated, tx.Commit(ctx)
}

// Edit changes a post's caption; only its author can.
func (s *Service) Edit(ctx context.Context, author auth.Principal, postID, caption string) (Post, error) {
	caption, err := cleanText(caption, maxCaption, "caption")
	if err != nil {
		return Post{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Post{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	edited, err := queries.EditPost(ctx, feeddb.EditPostParams{PostID: postID, AuthorID: author.UserID, Caption: caption})
	if errors.Is(err, pgx.ErrNoRows) {
		if caption == "" {
			return Post{}, apierr.BadRequest("VALIDATION_FAILED", "A post without photos needs some words.").WithDetails(map[string]string{"field": "caption"})
		}
		return Post{}, errPostNotFound
	}
	if err != nil {
		return Post{}, err
	}
	post, err := s.post(ctx, queries, author, edited.ID)
	if err != nil {
		return Post{}, err
	}
	if err := s.publisher.Publish(ctx, tx, realtime.Event{Topic: eventTopic(edited.EventID), Type: "feed.post.updated", Data: post, From: author.UserID}); err != nil {
		return Post{}, err
	}
	return post, tx.Commit(ctx)
}

// Delete removes a post; its author or the event's host can.
func (s *Service) Delete(ctx context.Context, viewer auth.Principal, postID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	eventID, err := s.queries.WithTx(tx).DeletePost(ctx, feeddb.DeletePostParams{PostID: postID, ViewerID: viewer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errPostNotFound
	}
	if err != nil {
		return err
	}
	if err := s.publisher.Publish(ctx, tx, realtime.Event{Topic: eventTopic(eventID), Type: "feed.post.deleted", Data: map[string]string{"id": postID}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Like likes or unlikes a post. Doing it twice changes nothing.
func (s *Service) Like(ctx context.Context, viewer auth.Principal, postID string, like bool) (int32, error) {
	result, err := s.queries.SetLike(ctx, feeddb.SetLikeParams{PostID: postID, ViewerID: viewer.UserID, Like: like})
	if err != nil {
		return 0, err
	}
	if !result.Found {
		return 0, errPostNotFound
	}
	return result.LikeCount, nil
}

// ---- comments ----

type Comment struct {
	ID        string    `json:"id"`
	PostID    string    `json:"postId"`
	Author    *Person   `json:"author"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
}

type CommentPage struct {
	Comments   []Comment `json:"comments"`
	NextCursor *string   `json:"nextCursor"`
}

// Comments is a page of a post's comments, oldest first.
func (s *Service) Comments(ctx context.Context, viewer auth.Principal, postID, rawCursor string, limit int32) (CommentPage, error) {
	if _, err := s.post(ctx, s.queries, viewer, postID); err != nil {
		return CommentPage{}, err
	}
	params := feeddb.CommentsParams{PostID: postID, ViewerID: viewer.UserID, RowLimit: limit + 1}
	if rawCursor != "" {
		at, id, err := cursor.Decode(rawCursor)
		if err != nil {
			return CommentPage{}, errBadCursor
		}
		params.AfterAt, params.AfterID = at, id
	}
	rows, err := s.queries.Comments(ctx, params)
	if err != nil {
		return CommentPage{}, err
	}
	page := CommentPage{Comments: make([]Comment, 0, len(rows))}
	if len(rows) > int(limit) {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next := cursor.Encode(last.CreatedAt, last.ID)
		page.NextCursor = &next
	}
	for _, row := range rows {
		page.Comments = append(page.Comments, commentFrom(row))
	}
	return page, nil
}

func commentFrom(row feeddb.CommentsRow) Comment {
	return Comment{ID: row.ID, PostID: row.PostID, Body: row.Body, CreatedAt: row.CreatedAt,
		Author: person(row.AuthorID, row.AuthorFullName, row.AuthorHandle, row.AuthorAvatarUrl)}
}

// Comment adds a comment and tells the post's author (in their inbox, and
// with a push unless they turned event chat off).
func (s *Service) Comment(ctx context.Context, author auth.Principal, postID, body string) (Comment, error) {
	body, err := cleanText(body, maxComment, "body")
	if err != nil {
		return Comment{}, err
	}
	if body == "" {
		return Comment{}, apierr.BadRequest("VALIDATION_FAILED", "Write a comment.").WithDetails(map[string]string{"field": "body"})
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Comment{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)
	result, err := queries.CreateComment(ctx, feeddb.CreateCommentParams{PostID: postID, AuthorID: author.UserID, Body: body})
	if err != nil {
		return Comment{}, err
	}
	if result.CommentID == "" {
		// The post is gone, hidden from this person, or they aren't taking
		// part in the event; none of which is worth telling apart.
		return Comment{}, errPostNotFound
	}
	rows, err := queries.Comments(ctx, feeddb.CommentsParams{PostID: postID, ViewerID: author.UserID, CommentID: &result.CommentID, RowLimit: 1})
	if err != nil {
		return Comment{}, err
	}
	if len(rows) != 1 {
		return Comment{}, errors.New("feed: the comment just made can't be read back")
	}
	comment := commentFrom(rows[0])
	if result.PostAuthorID != "" && comment.Author != nil {
		if _, err := s.notifier.Send(ctx, tx, notify.Notification{
			UserID: result.PostAuthorID, ActorID: author.UserID, EventID: result.EventID, Kind: notify.KindPostComment,
			Title: result.EventName, Body: comment.Author.FullName + " commented: " + body,
			Data: map[string]string{"postId": postID, "commentId": comment.ID},
		}); err != nil {
			return Comment{}, err
		}
	}
	if err := s.publisher.Publish(ctx, tx, realtime.Event{Topic: eventTopic(result.EventID), Type: "feed.comment.created", Data: comment, From: author.UserID}); err != nil {
		return Comment{}, err
	}
	return comment, tx.Commit(ctx)
}

// DeleteComment removes a comment: by its author, the post's author, or
// the event's host.
func (s *Service) DeleteComment(ctx context.Context, viewer auth.Principal, postID, commentID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	eventID, err := s.queries.WithTx(tx).DeleteComment(ctx, feeddb.DeleteCommentParams{PostID: postID, CommentID: commentID, ViewerID: viewer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return errCommentNotFound
	}
	if err != nil {
		return err
	}
	if err := s.publisher.Publish(ctx, tx, realtime.Event{Topic: eventTopic(eventID), Type: "feed.comment.deleted", Data: map[string]string{"id": commentID, "postId": postID}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Cleanup deletes posts past their 14 days.
func (s *Service) Cleanup(ctx context.Context) (int, error) {
	n, err := s.queries.DeleteOldPosts(ctx)
	return int(n), err
}
