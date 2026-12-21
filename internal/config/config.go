// Package config loads the service's settings from the environment.
//
// There are no built-in secrets. A missing or malformed secret stops the
// process at startup in every environment: a server that starts with an
// empty signing key verifies anything, which is worse than not starting.
package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Environment string

const (
	Development Environment = "development"
	Test        Environment = "test"
	Staging     Environment = "staging"
	Production  Environment = "production"
)

// Deployed reports whether real users or real money can reach this instance.
func (e Environment) Deployed() bool { return e == Staging || e == Production }

type Config struct {
	Env  Environment
	Port int

	DatabaseURL      string
	DBMaxConns       int32
	StatementTimeout time.Duration
	RedisURL         string

	// AccessTokenKey signs access tokens. Only the public half verifies them.
	AccessTokenKey ed25519.PrivateKey
	AccessTokenTTL time.Duration
	// RefreshTokenTTL is how long a device stays signed in without being used.
	RefreshTokenTTL time.Duration
	// TicketKey signs ticket barcodes, so scanners can verify them offline.
	// Separate from AccessTokenKey so either can be rotated on its own.
	TicketKey ed25519.PrivateKey
	// FieldKey encrypts sensitive columns (bank account numbers). 32 bytes.
	FieldKey []byte

	// CORSOrigins is an exact allowlist. There is no wildcard.
	CORSOrigins []string
	// TrustedProxyHops is how many reverse proxies sit in front of the service.
	// It decides which X-Forwarded-For entry is the client; 0 ignores the header.
	TrustedProxyHops int
	MaxBodyBytes     int64

	// EmailProvider is "resend", or "log" to print emails instead of sending.
	EmailProvider string
	ResendAPIKey  string
	EmailFrom     string
	// AdminURL is where the admin lives, for links in emails to the team.
	AdminURL string

	SlowRequest time.Duration
	// MaxQueries is the budget for a read; MaxWriteQueries for a request that
	// changes data, where a transaction adds its own round trips.
	MaxQueries      int
	MaxWriteQueries int
	// PlatformFeeBps is Vera's cut of a ticket, in basis points (500 = 5%).
	// It is copied onto each event when it is created, so changing it never
	// changes the price of an event already on sale.
	PlatformFeeBps int
	// PlatformFeeFlatKobo is the fixed part of Vera's fee on each ticket
	// sold (10000 = ₦100), on top of PlatformFeeBps. Frozen per event too.
	PlatformFeeFlatKobo int64
	// PayoutFeeMultiple is Vera's withdrawal fee as a multiple of
	// Paystack's transfer charge (3: a ₦100 charge means a ₦300 fee).
	PayoutFeeMultiple int
	// SavedCards lets people keep a card and pay with it in one tap. Turn it
	// off while the Paystack account can't charge a card again.
	SavedCards bool
	// SettleAfter is how long after a date ends its money can be withdrawn.
	SettleAfter time.Duration
	// PayoutHold pauses withdrawals after a payout account changes.
	PayoutHold time.Duration
	// NominatimBaseURL and NominatimUserAgent are for address lookup
	// (OpenStreetMap). OSM asks every caller to identify itself.
	NominatimBaseURL   string
	NominatimUserAgent string
	// PaystackSecretKey turns paid checkout on. Locally it may be empty
	// (free tickets still work); deployed it is required.
	PaystackSecretKey string
	PaystackBaseURL   string
	// CheckoutReturnURLs are the only places Paystack may send a buyer back
	// to after paying. The app picks one; it can't name its own.
	CheckoutReturnURLs []string
	// ExpoBaseURL is Expo's push service. ExpoAccessToken is optional; when
	// the Expo project requires it, pushes are refused without it.
	ExpoBaseURL     string
	ExpoAccessToken string
	// Cloudinary holds uploaded photos and videos. Locally it may be left
	// out (uploading is then off); deployed it is required.
	CloudinaryCloudName string
	CloudinaryAPIKey    string
	CloudinaryAPISecret string
	CloudinaryBaseURL   string
	// AssistantProvider is the assistant's model: "ollama" runs one on the
	// developer's machine; "claude" is the Claude API, required where real
	// people use it. AssistantModel is that provider's model name.
	AssistantProvider string
	AssistantModel    string
	OllamaBaseURL     string
	AnthropicAPIKey   string
	// AssistantTimeout bounds one call to the model.
	AssistantTimeout time.Duration
	// AssistantDailyLimit is how many questions anyone may ask a day.
	AssistantDailyLimit int
	// WeatherBaseURL is Open-Meteo; "off" turns weather off.
	WeatherBaseURL string
}

// Load reads the environment and reports every problem at once.
func Load() (*Config, error) {
	if err := loadDotEnv(".env"); err != nil {
		return nil, fmt.Errorf("reading .env: %w", err)
	}
	var problems []string
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	cfg := &Config{
		Env:                 Environment(getDefault("APP_ENV", string(Development))),
		Port:                intVar("PORT", 8080, fail),
		DatabaseURL:         os.Getenv("DATABASE_URL"),
		DBMaxConns:          poolSizeVar("DB_MAX_CONNS", 20, fail),
		StatementTimeout:    durationVar("DB_STATEMENT_TIMEOUT", 2*time.Second, fail),
		RedisURL:            os.Getenv("REDIS_URL"),
		AccessTokenTTL:      durationVar("ACCESS_TOKEN_TTL", 15*time.Minute, fail),
		RefreshTokenTTL:     durationVar("REFRESH_TOKEN_TTL", 30*24*time.Hour, fail),
		EmailProvider:       getDefault("EMAIL_PROVIDER", "log"),
		ResendAPIKey:        os.Getenv("RESEND_API_KEY"),
		EmailFrom:           os.Getenv("EMAIL_FROM"),
		MaxWriteQueries:     intVar("PERF_MAX_WRITE_QUERIES", 8, fail),
		PlatformFeeBps:      intVar("PLATFORM_FEE_BPS", 500, fail),
		PlatformFeeFlatKobo: int64(intVar("PLATFORM_FEE_FLAT_KOBO", 10000, fail)),
		PayoutFeeMultiple:   intVar("PAYOUT_FEE_MULTIPLE", 3, fail),
		SavedCards:          getDefault("SAVED_CARDS", "on") != "off",
		SettleAfter:         durationVar("SETTLE_AFTER", 24*time.Hour, fail),
		PayoutHold:          durationVar("PAYOUT_HOLD", 24*time.Hour, fail),
		NominatimBaseURL:    getDefault("NOMINATIM_BASE_URL", "https://nominatim.openstreetmap.org"),
		NominatimUserAgent:  getDefault("NOMINATIM_USER_AGENT", "VeraEvents/2.0 (event address lookup)"),
		PaystackSecretKey:   os.Getenv("PAYSTACK_SECRET_KEY"),
		PaystackBaseURL:     getDefault("PAYSTACK_BASE_URL", "https://api.paystack.co"),
		CheckoutReturnURLs:  listVar("CHECKOUT_RETURN_URLS"),
		ExpoBaseURL:         getDefault("EXPO_BASE_URL", "https://exp.host"),
		ExpoAccessToken:     os.Getenv("EXPO_ACCESS_TOKEN"),
		CloudinaryCloudName: os.Getenv("CLOUDINARY_CLOUD_NAME"),
		CloudinaryAPIKey:    os.Getenv("CLOUDINARY_API_KEY"),
		CloudinaryAPISecret: os.Getenv("CLOUDINARY_API_SECRET"),
		CloudinaryBaseURL:   getDefault("CLOUDINARY_BASE_URL", "https://api.cloudinary.com"),
		AssistantProvider:   getDefault("ASSISTANT_PROVIDER", "ollama"),
		AssistantModel:      os.Getenv("ASSISTANT_MODEL"),
		OllamaBaseURL:       getDefault("OLLAMA_BASE_URL", "http://127.0.0.1:11434"),
		AnthropicAPIKey:     os.Getenv("ANTHROPIC_API_KEY"),
		AssistantTimeout:    durationVar("ASSISTANT_TIMEOUT", 30*time.Second, fail),
		AssistantDailyLimit: intVar("ASSISTANT_DAILY_LIMIT", 15, fail),
		WeatherBaseURL:      getDefault("WEATHER_BASE_URL", "https://api.open-meteo.com"),
		CORSOrigins:         listVar("CORS_ORIGINS"),
		AdminURL:            os.Getenv("ADMIN_URL"),
		TrustedProxyHops:    intVar("TRUSTED_PROXY_HOPS", 0, fail),
		MaxBodyBytes:        int64(intVar("MAX_BODY_BYTES", 1<<20, fail)),
		SlowRequest:         durationVar("PERF_SLOW_REQUEST", 200*time.Millisecond, fail),
		MaxQueries:          intVar("PERF_MAX_QUERIES", 3, fail),
	}

	if cfg.AdminURL != "" && !strings.HasPrefix(cfg.AdminURL, "https://") && (cfg.Env == Staging || cfg.Env == Production) {
		fail("ADMIN_URL must be https in %s", cfg.Env)
	}

	switch cfg.Env {
	case Development, Test, Staging, Production:
	default:
		fail("APP_ENV must be development, test, staging or production, not %q", cfg.Env)
	}

	if cfg.DatabaseURL == "" {
		fail("DATABASE_URL is required")
	} else if err := checkDatabaseURL(cfg.DatabaseURL, cfg.Env); err != nil {
		fail("DATABASE_URL: %v", err)
	}

	if cfg.RedisURL == "" {
		fail("REDIS_URL is required")
	} else if cfg.Env.Deployed() && !strings.HasPrefix(cfg.RedisURL, "rediss://") && !onThisMachine(cfg.RedisURL) {
		fail("REDIS_URL must use TLS (rediss://) in %s, unless Redis runs on this machine", cfg.Env)
	}

	cfg.AccessTokenKey = signingKeyVar("ACCESS_TOKEN_PRIVATE_KEY", fail)
	cfg.TicketKey = signingKeyVar("TICKET_SIGNING_PRIVATE_KEY", fail)
	if cfg.AccessTokenKey != nil && cfg.AccessTokenKey.Equal(cfg.TicketKey) {
		fail("ACCESS_TOKEN_PRIVATE_KEY and TICKET_SIGNING_PRIVATE_KEY must be different keys")
	}

	cfg.FieldKey = bytesVar("FIELD_ENCRYPTION_KEY", 32, fail)

	for _, origin := range cfg.CORSOrigins {
		if origin == "*" {
			fail("CORS_ORIGINS cannot contain *; list each web origin")
			continue
		}
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Path != "" {
			fail("CORS_ORIGINS: %q is not an origin like https://vera.app", origin)
		} else if cfg.Env.Deployed() && parsed.Scheme != "https" {
			fail("CORS_ORIGINS: %q must be https in %s", origin, cfg.Env)
		}
	}

	switch cfg.EmailProvider {
	case "resend":
		if cfg.ResendAPIKey == "" {
			fail("RESEND_API_KEY is required when EMAIL_PROVIDER=resend")
		}
		if cfg.EmailFrom == "" {
			fail("EMAIL_FROM is required when EMAIL_PROVIDER=resend")
		}
	case "log":
		// The log mailer prints sign-in codes; fine on a laptop, never where
		// real accounts live.
		if cfg.Env.Deployed() {
			fail("EMAIL_PROVIDER=log is not allowed in %s; use resend", cfg.Env)
		}
	default:
		fail("EMAIL_PROVIDER must be resend or log, not %q", cfg.EmailProvider)
	}

	switch {
	case cfg.Env.Deployed() && cfg.PaystackSecretKey == "":
		fail("PAYSTACK_SECRET_KEY is required in %s", cfg.Env)
	case cfg.Env == Production && !strings.HasPrefix(cfg.PaystackSecretKey, "sk_live_"):
		fail("PAYSTACK_SECRET_KEY must be a live key (sk_live_) in production")
	case cfg.Env != Production && strings.HasPrefix(cfg.PaystackSecretKey, "sk_live_"):
		fail("PAYSTACK_SECRET_KEY is a live key; use a test key (sk_test_) outside production")
	}
	if cfg.Env.Deployed() && !strings.HasPrefix(cfg.PaystackBaseURL, "https://") {
		fail("PAYSTACK_BASE_URL must be https in %s", cfg.Env)
	}
	if cfg.Env.Deployed() && !strings.HasPrefix(cfg.ExpoBaseURL, "https://") {
		fail("EXPO_BASE_URL must be https in %s", cfg.Env)
	}
	if cfg.Env.Deployed() && (cfg.CloudinaryCloudName == "" || cfg.CloudinaryAPIKey == "" || cfg.CloudinaryAPISecret == "") {
		fail("CLOUDINARY_CLOUD_NAME, CLOUDINARY_API_KEY and CLOUDINARY_API_SECRET are required in %s", cfg.Env)
	}
	if cfg.Env.Deployed() && !strings.HasPrefix(cfg.CloudinaryBaseURL, "https://") {
		fail("CLOUDINARY_BASE_URL must be https in %s", cfg.Env)
	}
	switch cfg.AssistantProvider {
	case "claude":
		if cfg.AnthropicAPIKey == "" {
			fail("ANTHROPIC_API_KEY is required when ASSISTANT_PROVIDER=claude")
		}
		if cfg.AssistantModel == "" {
			cfg.AssistantModel = "claude-opus-5-5"
		}
	case "ollama":
		// A model on someone's laptop: never where real people are.
		if cfg.Env.Deployed() {
			fail("ASSISTANT_PROVIDER=ollama is not allowed in %s; use claude", cfg.Env)
		}
		if cfg.AssistantModel == "" {
			cfg.AssistantModel = "qwen2.5:3b"
		}
	default:
		fail("ASSISTANT_PROVIDER must be claude or ollama, not %q", cfg.AssistantProvider)
	}
	if cfg.AssistantDailyLimit < 1 || cfg.AssistantDailyLimit > 1000 {
		fail("ASSISTANT_DAILY_LIMIT must be between 1 and 1000")
	}
	if cfg.AssistantTimeout < time.Second || cfg.AssistantTimeout > 2*time.Minute {
		fail("ASSISTANT_TIMEOUT must be between 1s and 2m")
	}
	if cfg.WeatherBaseURL == "off" {
		cfg.WeatherBaseURL = ""
	} else if cfg.Env.Deployed() && !strings.HasPrefix(cfg.WeatherBaseURL, "https://") {
		fail("WEATHER_BASE_URL must be https in %s", cfg.Env)
	}
	for _, raw := range cfg.CheckoutReturnURLs {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Scheme == "" || (parsed.Scheme == "http" && cfg.Env.Deployed()) {
			fail("CHECKOUT_RETURN_URLS has an address that isn't allowed: %q", raw)
		}
	}
	if cfg.PlatformFeeBps < 0 || cfg.PlatformFeeBps > 3000 {
		fail("PLATFORM_FEE_BPS must be between 0 and 3000 (30%%)")
	}
	if cfg.PayoutFeeMultiple < 1 || cfg.PayoutFeeMultiple > 10 {
		fail("PAYOUT_FEE_MULTIPLE must be between 1 and 10")
	}
	if cfg.SettleAfter < 0 || cfg.PayoutHold < 0 {
		fail("SETTLE_AFTER and PAYOUT_HOLD can't be negative")
	}
	if cfg.PlatformFeeFlatKobo < 0 || cfg.PlatformFeeFlatKobo > 1000000 {
		fail("PLATFORM_FEE_FLAT_KOBO must be between 0 and 1000000 (₦10,000)")
	}
	if cfg.TrustedProxyHops < 0 {
		fail("TRUSTED_PROXY_HOPS cannot be negative")
	} else if cfg.Env.Deployed() && cfg.TrustedProxyHops == 0 {
		// Behind a load balancer with no hops trusted, every caller looks
		// like the balancer, and per-address limits would block everyone at once.
		fail("TRUSTED_PROXY_HOPS must be at least 1 in %s (the load balancer in front of the API)", cfg.Env)
	}
	if cfg.AccessTokenTTL > time.Hour {
		fail("ACCESS_TOKEN_TTL above 1h defeats short-lived tokens")
	}

	if len(problems) > 0 {
		return nil, errors.New("invalid configuration:\n  - " + strings.Join(problems, "\n  - "))
	}
	return cfg, nil
}

// Deployed environments must reach Postgres over TLS.
func checkDatabaseURL(raw string, env Environment) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		return errors.New("must be a postgres:// URL")
	}
	if !env.Deployed() || onThisMachine(raw) {
		return nil
	}
	switch mode := parsed.Query().Get("sslmode"); mode {
	case "verify-full", "verify-ca", "require":
		return nil
	default:
		return fmt.Errorf("sslmode must be require, verify-ca or verify-full in %s (got %q)", env, mode)
	}
}

// onThisMachine is a database or cache reached without leaving the host:
// localhost, a loopback address, or a container on the same Docker network
// (a bare service name such as "redis"). Traffic to anything else crosses a
// network someone else runs, so it must be encrypted.
func onThisMachine(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return host != "" && !strings.Contains(host, ".")
}

func getDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func intVar(name string, fallback int, fail func(string, ...any)) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		fail("%s must be a whole number", name)
		return fallback
	}
	return value
}

// A pool this large would exhaust Postgres long before it helped.
const maxPoolSize = 500

func poolSizeVar(name string, fallback int32, fail func(string, ...any)) int32 {
	value := intVar(name, int(fallback), fail)
	if value < 1 || value > maxPoolSize {
		fail("%s must be between 1 and %d", name, maxPoolSize)
		return fallback
	}
	return int32(value)
}

func durationVar(name string, fallback time.Duration, fail func(string, ...any)) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		fail("%s must be a duration like 15m or 200ms", name)
		return fallback
	}
	return value
}

func listVar(name string) []string {
	var out []string
	for _, item := range strings.Split(os.Getenv(name), ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, strings.TrimSuffix(item, "/"))
		}
	}
	return out
}

func bytesVar(name string, size int, fail func(string, ...any)) []byte {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		fail("%s is required (generate one with: go run ./cmd/keygen)", name)
		return nil
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(decoded) != size {
		fail("%s must be %d bytes, base64-encoded", name, size)
		return nil
	}
	return decoded
}

// An Ed25519 private key is stored as its 32-byte seed.
func signingKeyVar(name string, fail func(string, ...any)) ed25519.PrivateKey {
	seed := bytesVar(name, ed25519.SeedSize, fail)
	if seed == nil {
		return nil
	}
	return ed25519.NewKeyFromSeed(seed)
}
