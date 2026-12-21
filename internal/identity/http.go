package identity

import (
	"crypto/sha256"
	"encoding/hex"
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

// Limits per caller address. They are generous on purpose: Nigerian mobile
// networks put thousands of phones behind one address (carrier-grade NAT),
// so a tight per-address limit would turn away real people at a launch or a
// venue. The real protection is per inbox: 5 sign-in codes an hour from any
// one network (below), a 30-second cooldown and 30 codes a day per email
// (in the database), 5 wrong tries per code, and a 6-digit code that dies
// after 10 minutes. These address limits only stop one machine hammering
// the API.
var (
	limitCodeRequest = ratelimit.Rule{Name: "auth_code_request", Max: 300, Per: time.Hour}
	limitCodeVerify  = ratelimit.Rule{Name: "auth_code_verify", Max: 300, Per: 10 * time.Minute}
	// Sign-in codes for one inbox from one network. Someone elsewhere asking
	// for codes to your email doesn't use up yours.
	limitCodePerNetwork = ratelimit.Rule{Name: "auth_code_inbox_network", Max: 5, Per: time.Hour}
	limitSignup         = ratelimit.Rule{Name: "auth_signup", Max: 200, Per: time.Hour}
	limitRefresh        = ratelimit.Rule{Name: "auth_refresh", Max: 1200, Per: time.Minute}
	limitHandleCheck    = ratelimit.Rule{Name: "handle_check", Max: 60, Per: time.Minute}
	// Per account: each of these sends an email or checks a code.
	limitAccountCode = ratelimit.Rule{Name: "account_code", Max: 10, Per: time.Hour}
	limitAccountTry  = ratelimit.Rule{Name: "account_code_verify", Max: 20, Per: 10 * time.Minute}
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
		r.Patch("/me/preferences", h.updatePreferences)
		r.Post("/me/onboarding/complete", h.completeOnboarding)
		r.With(h.limiter.Middleware(limitHandleCheck, principalKey)).Get("/handles/{handle}", h.handleAvailability)

		r.With(h.limiter.Middleware(limitAccountCode, principalKey)).Post("/me/email/change", h.requestEmailChange)
		r.With(h.limiter.Middleware(limitAccountTry, principalKey)).Post("/me/email/confirm", h.confirmEmailChange)
		r.Delete("/me/email/change", h.cancelEmailChange)

		r.Get("/me/deletion", h.deletionCheck)
		r.With(h.limiter.Middleware(limitAccountCode, principalKey)).Post("/me/deletion/code", h.requestDeletionCode)
		r.With(h.limiter.Middleware(limitAccountTry, principalKey)).Post("/me/deletion", h.deleteAccount)

		r.Get("/sessions", h.listSessions)
		r.Post("/sessions/revoke-others", h.revokeOtherSessions)
		r.Delete("/sessions/{sessionID}", h.revokeSession)
		r.Put("/sessions/current/push-token", h.registerPushToken)
		r.Delete("/sessions/current/push-token", h.removePushToken)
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
	// The email is hashed so the limiter's keys don't hold addresses.
	inbox := sha256.Sum256([]byte(email))
	key := hex.EncodeToString(inbox[:16]) + "|" + ratelimit.Network(httpx.ClientIP(r.Context()))
	limited, err := h.limiter.Allow(r.Context(), limitCodePerNetwork, key)
	if err != nil {
		httpx.Error(w, r, apierr.New(http.StatusServiceUnavailable, "UNAVAILABLE", "Try again in a moment."))
		return
	}
	if !limited.Allowed {
		httpx.Error(w, r, &apierr.Error{
			Status: http.StatusTooManyRequests, Code: "OTP_SEND_LIMIT",
			Message:           "Too many codes asked for this email. Try again later.",
			RetryAfterSeconds: int(limited.RetryAfter.Seconds()) + 1,
		})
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
		Phone     *string `json:"phoneNumber"`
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
	if err == nil && body.Phone != nil {
		phone := strings.TrimSpace(*body.Phone)
		if phone != "" && !phoneLike.MatchString(phone) {
			err = invalid("phoneNumber", "Enter a valid phone number.")
		} else {
			patch.Phone = &phone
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

var (
	categorySlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	// Expo push tokens, the only kind the app registers.
	expoPushToken = regexp.MustCompile(`^Expo(nent)?PushToken\[[A-Za-z0-9_-]{10,200}\]$`)
)

func (h *Handlers) updatePreferences(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		Theme               *string   `json:"theme"`
		WeeklyDigest        *bool     `json:"weeklyDigest"`
		ShareActivity       *bool     `json:"shareActivity"`
		MarketingOptIn      *bool     `json:"marketingOptIn"`
		PreferredCategories *[]string `json:"preferredCategories"`
		Push                *struct {
			Reminders *bool `json:"reminders"`
			Resale    *bool `json:"resale"`
			EventChat *bool `json:"eventChat"`
			Social    *bool `json:"social"`
			Watches   *bool `json:"watches"`
			Hosts     *bool `json:"hosts"`
		} `json:"push"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}

	patch := PreferencesPatch{
		Theme: body.Theme, WeeklyDigest: body.WeeklyDigest, ShareActivity: body.ShareActivity, MarketingOptIn: body.MarketingOptIn,
	}
	if body.Theme != nil {
		switch *body.Theme {
		case "system", "light", "dark":
		default:
			httpx.Error(w, r, invalid("theme", "Pick system, light or dark."))
			return
		}
	}
	if body.PreferredCategories != nil {
		picked := *body.PreferredCategories
		if len(picked) > 20 {
			httpx.Error(w, r, invalid("preferredCategories", "Pick up to 20."))
			return
		}
		seen := map[string]bool{}
		patch.PreferredCategories = make([]string, 0, len(picked))
		for _, slug := range picked {
			if !categorySlug.MatchString(slug) {
				httpx.Error(w, r, invalid("preferredCategories", "That category doesn't exist."))
				return
			}
			if !seen[slug] {
				seen[slug] = true
				patch.PreferredCategories = append(patch.PreferredCategories, slug)
			}
		}
	}
	if body.Push != nil {
		patch.PushReminders, patch.PushResale, patch.PushEventChat = body.Push.Reminders, body.Push.Resale, body.Push.EventChat
		patch.PushSocial, patch.PushWatches, patch.PushHosts = body.Push.Social, body.Push.Watches, body.Push.Hosts
	}

	profile, err := h.service.UpdatePreferences(r.Context(), p, patch)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"user": profile})
}

func (h *Handlers) completeOnboarding(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	profile, err := h.service.CompleteOnboarding(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"user": profile})
}

func (h *Handlers) requestEmailChange(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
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
	receipt, err := h.service.RequestEmailChange(r.Context(), p, email)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, receipt)
}

func (h *Handlers) confirmEmailChange(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		Email       string `json:"email"`
		Code        string `json:"code"`
		CurrentCode string `json:"currentCode"`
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
	code, currentCode := strings.TrimSpace(body.Code), strings.TrimSpace(body.CurrentCode)
	if !sixDigits.MatchString(code) {
		httpx.Error(w, r, invalid("code", "Enter the 6-digit code sent to your new email."))
		return
	}
	if !sixDigits.MatchString(currentCode) {
		httpx.Error(w, r, invalid("currentCode", "Enter the 6-digit code sent to your current email."))
		return
	}
	profile, err := h.service.ConfirmEmailChange(r.Context(), p, email, code, currentCode)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"user": profile})
}

func (h *Handlers) cancelEmailChange(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	if err := h.service.CancelEmailChange(r.Context(), p); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"cancelled": true})
}

func (h *Handlers) deletionCheck(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	check, err := h.service.DeletionCheck(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, check)
}

func (h *Handlers) requestDeletionCode(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	receipt, err := h.service.RequestDeletionCode(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, receipt)
}

func (h *Handlers) deleteAccount(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	code := strings.TrimSpace(body.Code)
	if !sixDigits.MatchString(code) {
		httpx.Error(w, r, invalid("code", "Enter the 6-digit code."))
		return
	}
	result, err := h.service.DeleteAccount(r.Context(), p, code)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"deleted": true, "eraseWithinDays": result.EraseWithinDays})
}

func (h *Handlers) registerPushToken(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	token := strings.TrimSpace(body.Token)
	if !expoPushToken.MatchString(token) {
		httpx.Error(w, r, invalid("token", "That isn't a push token Vera can use."))
		return
	}
	if err := h.service.RegisterPushToken(r.Context(), p, token); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"registered": true})
}

func (h *Handlers) removePushToken(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	if err := h.service.RemovePushToken(r.Context(), p); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"removed": true})
}
