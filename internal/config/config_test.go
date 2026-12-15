package config

import (
	"encoding/base64"
	"strings"
	"testing"
)

func key(fill byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = fill
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func validEnv(t *testing.T) {
	t.Helper()
	for name, value := range map[string]string{
		"APP_ENV":                    "development",
		"DATABASE_URL":               "postgres://vera:vera@localhost:5432/vera",
		"REDIS_URL":                  "redis://localhost:6379",
		"ACCESS_TOKEN_PRIVATE_KEY":   key(1),
		"TICKET_SIGNING_PRIVATE_KEY": key(2),
		"FIELD_ENCRYPTION_KEY":       key(3),
		"CORS_ORIGINS":               "http://localhost:3000",
	} {
		t.Setenv(name, value)
	}
}

func TestLoadAcceptsACompleteEnvironment(t *testing.T) {
	validEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MaxQueries != 3 || cfg.MaxBodyBytes != 1<<20 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadRefusesToStartWithoutSecrets(t *testing.T) {
	for _, name := range []string{"ACCESS_TOKEN_PRIVATE_KEY", "TICKET_SIGNING_PRIVATE_KEY", "FIELD_ENCRYPTION_KEY", "DATABASE_URL", "REDIS_URL"} {
		t.Run(name, func(t *testing.T) {
			validEnv(t)
			t.Setenv(name, "")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("want an error naming %s, got %v", name, err)
			}
		})
	}
}

func TestLoadRejectsUnsafeSettings(t *testing.T) {
	cases := map[string]struct{ name, value, want string }{
		"wildcard origin":         {"CORS_ORIGINS", "*", "cannot contain *"},
		"short key":               {"FIELD_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString([]byte("short")), "32 bytes"},
		"one key for two jobs":    {"TICKET_SIGNING_PRIVATE_KEY", key(1), "must be different keys"},
		"long-lived access token": {"ACCESS_TOKEN_TTL", "24h", "defeats short-lived"},
	}
	for label, tc := range cases {
		t.Run(label, func(t *testing.T) {
			validEnv(t)
			t.Setenv(tc.name, tc.value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestDeployedEnvironmentsRequireEncryptedConnections(t *testing.T) {
	validEnv(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("CORS_ORIGINS", "https://vera.app")
	// Hosts across a network: both must be encrypted.
	t.Setenv("DATABASE_URL", "postgres://vera:vera@db.example.com:5432/vera")
	t.Setenv("REDIS_URL", "redis://cache.example.com:6379")

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "sslmode") || !strings.Contains(err.Error(), "rediss://") {
		t.Fatalf("want sslmode and rediss errors, got %v", err)
	}

	if !strings.Contains(err.Error(), "EMAIL_PROVIDER=log is not allowed") {
		t.Fatalf("the log mailer must be refused in production, got %v", err)
	}
	if !strings.Contains(err.Error(), "CLOUDINARY_CLOUD_NAME") {
		t.Fatalf("uploads must be configured in production, got %v", err)
	}
	if !strings.Contains(err.Error(), "ASSISTANT_PROVIDER=ollama is not allowed") {
		t.Fatalf("a local model must be refused in production, got %v", err)
	}
	t.Setenv("ASSISTANT_PROVIDER", "claude")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Fatalf("Claude needs its key, got %v", err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-example")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXY_HOPS") {
		t.Fatalf("deployed without trusted proxy hops should fail, got %v", err)
	}
	t.Setenv("TRUSTED_PROXY_HOPS", "1")

	t.Setenv("EMAIL_PROVIDER", "resend")
	t.Setenv("RESEND_API_KEY", "re_test")
	t.Setenv("EMAIL_FROM", "Vera <hello@vera.app>")
	t.Setenv("DATABASE_URL", "postgres://vera:vera@db.internal:5432/vera?sslmode=verify-full")
	t.Setenv("REDIS_URL", "rediss://cache.internal:6379")
	t.Setenv("PAYSTACK_SECRET_KEY", "sk_live_example")
	t.Setenv("CLOUDINARY_CLOUD_NAME", "vera")
	t.Setenv("CLOUDINARY_API_KEY", "123456")
	t.Setenv("CLOUDINARY_API_SECRET", "example-secret")
	if _, err := Load(); err != nil {
		t.Fatalf("Load with TLS: %v", err)
	}

	// On the same machine (a Docker service name or loopback) plain is fine:
	// that traffic never leaves the host.
	for _, local := range [][2]string{
		{"postgres://vera:vera@postgres:5432/vera", "redis://redis:6379"},
		{"postgres://vera:vera@127.0.0.1:5432/vera", "redis://localhost:6379"},
	} {
		t.Setenv("DATABASE_URL", local[0])
		t.Setenv("REDIS_URL", local[1])
		if _, err := Load(); err != nil {
			t.Fatalf("Load with %v on this machine: %v", local, err)
		}
	}
	// A private address on another machine is still a network: no exception.
	t.Setenv("REDIS_URL", "redis://10.0.0.5:6379")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "rediss://") {
		t.Fatalf("a Redis on another machine must use TLS, got %v", err)
	}
}

func TestPaystackKeysMatchTheEnvironment(t *testing.T) {
	validEnv(t)
	t.Setenv("PAYSTACK_SECRET_KEY", "sk_live_example")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "use a test key") {
		t.Fatalf("a live key must be refused outside production, got %v", err)
	}
	t.Setenv("PAYSTACK_SECRET_KEY", "sk_test_example")
	t.Setenv("CHECKOUT_RETURN_URLS", "vera://checkout/done,not a url")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "CHECKOUT_RETURN_URLS") {
		t.Fatalf("a bad return address must be refused, got %v", err)
	}
}
