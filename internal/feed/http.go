package feed

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
)

var (
	limitPost    = ratelimit.Rule{Name: "feed_post", Max: 30, Per: time.Hour}
	limitComment = ratelimit.Rule{Name: "feed_comment", Max: 60, Per: time.Minute}
	limitLike    = ratelimit.Rule{Name: "feed_like", Max: 120, Per: time.Minute}

	uuidLike     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	clientIDLike = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type Handlers struct {
	service  *Service
	tokens   *auth.Tokens
	sessions auth.SessionChecker
	limiter  *ratelimit.Limiter
}

func NewHandlers(service *Service, tokens *auth.Tokens, sessions auth.SessionChecker, limiter *ratelimit.Limiter) *Handlers {
	return &Handlers{service: service, tokens: tokens, sessions: sessions, limiter: limiter}
}

func (h *Handlers) Routes(router chi.Router) {
	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))
		r.Get("/events/{eventID}/feed", h.feed)
		r.With(h.limiter.Middleware(limitPost, principalKey)).Post("/events/{eventID}/feed", h.create)
		r.Get("/people/{userID}/posts", h.personPosts)
		r.Get("/posts/{postID}", h.post)
		r.Patch("/posts/{postID}", h.edit)
		r.Delete("/posts/{postID}", h.delete)
		r.With(h.limiter.Middleware(limitLike, principalKey)).Put("/posts/{postID}/like", h.like)
		r.With(h.limiter.Middleware(limitLike, principalKey)).Delete("/posts/{postID}/like", h.unlike)
		r.Get("/posts/{postID}/comments", h.comments)
		r.With(h.limiter.Middleware(limitComment, principalKey)).Post("/posts/{postID}/comments", h.comment)
		r.Delete("/posts/{postID}/comments/{commentID}", h.deleteComment)
	})
}

func principalKey(r *http.Request) string {
	principal, _ := auth.From(r.Context())
	return principal.UserID
}

func principal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
	}
	return p, ok
}

func pathID(w http.ResponseWriter, r *http.Request, name string, notFound error) (string, bool) {
	id := chi.URLParam(r, name)
	if !uuidLike.MatchString(id) {
		httpx.Error(w, r, notFound)
		return "", false
	}
	return strings.ToLower(id), true
}

func limitParam(r *http.Request, fallback, max int32) (int32, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || value < 1 || value > int64(max) {
		return 0, apierr.BadRequest("VALIDATION_FAILED", "limit must be between 1 and "+strconv.Itoa(int(max))+".")
	}
	return int32(value), nil
}

func (h *Handlers) feed(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	limit, err := limitParam(r, 10, 30)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page, err := h.service.Feed(r.Context(), p, eventID, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

var errPersonNotFound = apierr.New(404, "PERSON_NOT_FOUND", "That person doesn't exist.")

// personPosts: ?scope=authored (default) for what someone posted, or
// hosted for what was posted on the events they host. "me" is the viewer.
func (h *Handlers) personPosts(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	personID := p.UserID
	if chi.URLParam(r, "userID") != "me" {
		if personID, ok = pathID(w, r, "userID", errPersonNotFound); !ok {
			return
		}
	}
	var hosted bool
	switch r.URL.Query().Get("scope") {
	case "", "authored":
	case "hosted":
		hosted = true
	default:
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "scope is authored or hosted.").WithDetails(map[string]string{"field": "scope"}))
		return
	}
	limit, err := limitParam(r, 12, 50)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page, err := h.service.PersonPosts(r.Context(), p, personID, hosted, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) create(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	eventID, ok := pathID(w, r, "eventID", errEventNotFound)
	if !ok {
		return
	}
	var body struct {
		Caption   string   `json:"caption"`
		UploadIDs []string `json:"uploadIds"`
		ClientID  string   `json:"clientId"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if body.ClientID != "" && !clientIDLike.MatchString(body.ClientID) {
		httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "clientId is 1 to 64 letters, digits, - or _.").WithDetails(map[string]string{"field": "clientId"}))
		return
	}
	ids := make([]string, 0, len(body.UploadIDs))
	for _, id := range body.UploadIDs {
		if !uuidLike.MatchString(id) {
			httpx.Error(w, r, apierr.BadRequest("VALIDATION_FAILED", "uploadIds must be upload ids.").WithDetails(map[string]string{"field": "uploadIds"}))
			return
		}
		ids = append(ids, strings.ToLower(id))
	}
	post, repeated, err := h.service.Create(r.Context(), p, eventID, PostInput{Caption: body.Caption, UploadIDs: ids, ClientID: body.ClientID})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	status := http.StatusCreated
	if repeated {
		status = http.StatusOK
	}
	httpx.JSON(w, status, map[string]any{"post": post})
}

func (h *Handlers) post(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	postID, ok := pathID(w, r, "postID", errPostNotFound)
	if !ok {
		return
	}
	post, err := h.service.Post(r.Context(), p, postID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"post": post})
}

func (h *Handlers) edit(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	postID, ok := pathID(w, r, "postID", errPostNotFound)
	if !ok {
		return
	}
	var body struct {
		Caption string `json:"caption"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	post, err := h.service.Edit(r.Context(), p, postID, body.Caption)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"post": post})
}

func (h *Handlers) delete(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	postID, ok := pathID(w, r, "postID", errPostNotFound)
	if !ok {
		return
	}
	if err := h.service.Delete(r.Context(), p, postID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (h *Handlers) like(w http.ResponseWriter, r *http.Request)   { h.setLike(w, r, true) }
func (h *Handlers) unlike(w http.ResponseWriter, r *http.Request) { h.setLike(w, r, false) }

func (h *Handlers) setLike(w http.ResponseWriter, r *http.Request, like bool) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	postID, ok := pathID(w, r, "postID", errPostNotFound)
	if !ok {
		return
	}
	count, err := h.service.Like(r.Context(), p, postID, like)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"likedByMe": like, "likeCount": count})
}

func (h *Handlers) comments(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	postID, ok := pathID(w, r, "postID", errPostNotFound)
	if !ok {
		return
	}
	limit, err := limitParam(r, 30, 60)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page, err := h.service.Comments(r.Context(), p, postID, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) comment(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	postID, ok := pathID(w, r, "postID", errPostNotFound)
	if !ok {
		return
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	comment, err := h.service.Comment(r.Context(), p, postID, body.Body)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"comment": comment})
}

func (h *Handlers) deleteComment(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	postID, ok := pathID(w, r, "postID", errPostNotFound)
	if !ok {
		return
	}
	commentID, ok := pathID(w, r, "commentID", errCommentNotFound)
	if !ok {
		return
	}
	if err := h.service.DeleteComment(r.Context(), p, postID, commentID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"deleted": true})
}
