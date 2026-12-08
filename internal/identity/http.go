package identity

import (
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
)

// Limits per caller address. The per-inbox rules (cooldown, sends per hour,
// wrong attempts) are enforced separately, in the database.
var (
	limitCodeRequest = ratelimit.Rule{Name: "auth_code_request", Max: 20, Per: time.Hour}
	limitCodeVerify  = ratelimit.Rule{Name: "auth_code_verify", Max: 30, Per: 10 * time.Minute}
	limitSignup      = ratelimit.Rule{Name: "auth_signup", Max: 10, Per: time.Hour}
	limitRefresh     = ratelimit.Rule{Name: "auth_refresh", Max: 120, Per: time.Minute}
	limitHandleCheck = ratelimit.Rule{Name: "handle_check", Max: 60, Per: time.Minute}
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

// Routes mounts identity under the API root.
func (h *Handlers) Routes(router chi.Router) {
	router.Route("/auth", func(r chi.Router) {
		r.With(h.limiter.ByIP(limitCodeRequest)).Post("/code", h.requestCode)
		r.With(h.limiter.ByIP(limitCodeVerify)).Post("/code/verify", h.verifyCode)
		r.With(h.limiter.ByIP(limitSignup)).Post("/signup", h.signup)
		r.With(h.limiter.ByIP(limitRefresh)).Post("/refresh", h.refresh)
		r.Post("/signout", h.signOut)
	})

	router.Group(func(r chi.Router) {
		r.Use(auth.Require(h.tokens, h.sessions))

		r.Get("/me", h.me)
		r.Patch("/me", h.updateMe)
		r.With(h.limiter.Middleware(limitHandleCheck, principalKey)).Get("/handles/{handle}", h.handleAvailability)

		r.Get("/sessions", h.listSessions)
		r.Post("/sessions/revoke-others", h.revokeOtherSessions)
		r.Delete("/sessions/{sessionID}", h.revokeSession)
	})
}

func principalKey(r *http.Request) string {
	principal, _ := auth.From(r.Context())
	return principal.UserID
}

// principal is always present behind auth.Require; the check keeps a wiring
// mistake from turning into a request that acts as nobody.
func principal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.From(r.Context())
	if !ok {
		httpx.Error(w, r, apierr.Unauthorized("Sign in to continue."))
	}
	return p, ok
}

// ---- input rules ----

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

func cleanEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Address != email || len(email) > 254 || !strings.Contains(email[strings.LastIndex(email, "@")+1:], ".") {
		return "", invalid("email", "Enter a valid email address.")
	}
	return email, nil
}

var (
	sixDigits = regexp.MustCompile(`^\d{6}$`)
	phoneLike = regexp.MustCompile(`^\+?[0-9 ()-]{7,20}$`)
	uuidLike  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// text trims a free-text field and bounds its length in characters.
func text(field, raw string, minLength, maxLength int) (string, error) {
	value := strings.TrimSpace(raw)
	length := utf8.RuneCountInString(value)
	if length < minLength {
		return "", invalid(field, "This can't be empty.")
	}
	if length > maxLength {
		return "", invalid(field, "That's too long.")
	}
	if strings.ContainsRune(value, 0) {
		return "", invalid(field, "That contains a character we can't store.")
	}
	return value, nil
}

func cleanDevice(device Device, r *http.Request) Device {
	trim := func(value string, max int) string {
		value = strings.TrimSpace(strings.ReplaceAll(value, "\x00", ""))
		if utf8.RuneCountInString(value) > max {
			value = string([]rune(value)[:max])
		}
		return value
	}
	platform := strings.ToLower(strings.TrimSpace(device.Platform))
	switch platform {
	case "ios", "android", "web":
	default:
		platform = "unknown"
	}
	return Device{
		Name: trim(device.Name, 80), Platform: platform,
		AppVersion: trim(device.AppVersion, 32), UserAgent: trim(r.UserAgent(), 300),
	}
}

// Profile pictures must live on Vera's image host. Accepting any URL would
// let someone point every viewer's app at a server they control.
func cleanAvatarURL(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "res.cloudinary.com" || len(value) > 500 {
		return "", invalid("avatarUrl", "That picture isn't hosted by Vera.")
	}
	return value, nil
}

// ---- handlers ----

func (h *Handlers) requestCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	email, err := cleanEmail(body.Email)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	receipt, err := h.service.RequestCode(r.Context(), email)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, receipt)
}

func (h *Handlers) verifyCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email  string `json:"email"`
		Code   string `json:"code"`
		Device Device `json:"device"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	email, err := cleanEmail(body.Email)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	code := strings.TrimSpace(body.Code)
	if !sixDigits.MatchString(code) {
		httpx.Error(w, r, invalid("code", "Enter the 6-digit code."))
		return
	}
	result, err := h.service.VerifyCode(r.Context(), email, code, cleanDevice(body.Device, r))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}

func (h *Handlers) signup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SignupToken    string `json:"signupToken"`
		FullName       string `json:"fullName"`
		PhoneNumber    string `json:"phoneNumber"`
		MarketingOptIn bool   `json:"marketingOptIn"`
		Device         Device `json:"device"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	fullName, err := text("fullName", body.FullName, 1, 120)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	phone := strings.TrimSpace(body.PhoneNumber)
	if phone != "" && !phoneLike.MatchString(phone) {
		httpx.Error(w, r, invalid("phoneNumber", "Enter a valid phone number."))
		return
	}
	result, err := h.service.CompleteSignup(r.Context(), SignupInput{
		SignupToken: strings.TrimSpace(body.SignupToken), FullName: fullName, PhoneNumber: phone,
		MarketingOptIn: body.MarketingOptIn, Device: cleanDevice(body.Device, r),
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, result)
}

type refreshBody struct {
	RefreshToken string `json:"refreshToken"`
}

func (h *Handlers) refresh(w http.ResponseWriter, r *http.Request) {
	var body refreshBody
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if body.RefreshToken == "" || len(body.RefreshToken) > 200 {
		httpx.Error(w, r, errSession)
		return
	}
	tokens, err := h.service.Refresh(r.Context(), body.RefreshToken)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"session": tokens})
}

func (h *Handlers) signOut(w http.ResponseWriter, r *http.Request) {
	var body refreshBody
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if body.RefreshToken != "" && len(body.RefreshToken) <= 200 {
		if err := h.service.SignOut(r.Context(), body.RefreshToken); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"signedOut": true})
}

func (h *Handlers) me(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	profile, err := h.service.Me(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"user": profile})
}

func (h *Handlers) updateMe(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		FullName  *string `json:"fullName"`
		Handle    *string `json:"handle"`
		AvatarURL *string `json:"avatarUrl"`
		Bio       *string `json:"bio"`
		Title     *string `json:"title"`
		City      *string `json:"city"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}

	var patch ProfilePatch
	var err error
	clean := func(field string, raw *string, minLength, maxLength int) *string {
		if raw == nil || err != nil {
			return nil
		}
		var value string
		if value, err = text(field, *raw, minLength, maxLength); err != nil {
			return nil
		}
		return &value
	}
	patch.FullName = clean("fullName", body.FullName, 1, 120)
	patch.Bio = clean("bio", body.Bio, 0, 280)
	patch.Title = clean("title", body.Title, 0, 80)
	patch.City = clean("city", body.City, 0, 80)

	if err == nil && body.Handle != nil {
		handle := NormalizeHandle(*body.Handle)
		if err = ValidateHandle(handle); err == nil {
			patch.Handle = &handle
		}
	}
	if err == nil && body.AvatarURL != nil {
		var avatar string
		if avatar, err = cleanAvatarURL(*body.AvatarURL); err == nil {
			patch.AvatarURL = &avatar
		}
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}

	profile, err := h.service.UpdateProfile(r.Context(), p, patch)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"user": profile})
}

func (h *Handlers) handleAvailability(w http.ResponseWriter, r *http.Request) {
	result, err := h.service.HandleAvailability(r.Context(), chi.URLParam(r, "handle"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}

func (h *Handlers) listSessions(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	sessions, err := h.service.ListSessions(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (h *Handlers) revokeSession(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	sessionID := chi.URLParam(r, "sessionID")
	if !uuidLike.MatchString(sessionID) {
		httpx.Error(w, r, apierr.NotFound("That session doesn't exist."))
		return
	}
	if err := h.service.RevokeSession(r.Context(), p, sessionID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"revoked": true})
}

func (h *Handlers) revokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	count, err := h.service.RevokeOtherSessions(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]int{"revoked": count})
}
