package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/config"
)

type check struct{ err error }

func (c check) Ping(context.Context) error { return c.err }

func router(checks map[string]Pinger) http.Handler {
	return NewRouter(Deps{
		Config: &config.Config{
			Env: config.Production, CORSOrigins: []string{"https://vera.app"},
			MaxBodyBytes: 1 << 20, SlowRequest: time.Second, MaxQueries: 3,
		},
		Checks: checks,
	})
}

func get(handler http.Handler, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder
}

func TestEveryResponseCarriesTheSecurityAndTimingHeaders(t *testing.T) {
	for _, path := range []string{"/health", "/nope"} {
		response := get(router(nil), path)
		for name, want := range map[string]string{
			"X-Content-Type-Options":    "nosniff",
			"X-Frame-Options":           "DENY",
			"Referrer-Policy":           "no-referrer",
			"Content-Security-Policy":   "default-src 'none'; frame-ancestors 'none'",
			"Strict-Transport-Security": "max-age=63072000; includeSubDomains",
			"Cache-Control":             "no-store",
		} {
			if got := response.Header().Get(name); got != want {
				t.Errorf("%s %s = %q, want %q", path, name, got, want)
			}
		}
		if !regexp.MustCompile(`^db;dur=[\d.]+;desc="0 queries", total;dur=[\d.]+$`).MatchString(response.Header().Get("Server-Timing")) {
			t.Errorf("%s Server-Timing = %q", path, response.Header().Get("Server-Timing"))
		}
		if response.Header().Get("X-Request-Id") == "" {
			t.Errorf("%s has no request id", path)
		}
	}
}

func TestUnknownRoutesAnswerInTheErrorEnvelope(t *testing.T) {
	response := get(router(nil), "/nope")
	if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"success":false`) || !strings.Contains(response.Body.String(), `"code":"NOT_FOUND"`) {
		t.Fatalf("got %d %s", response.Code, response.Body.String())
	}
}

func TestReadyReflectsDependenciesWithoutLeakingErrors(t *testing.T) {
	if response := get(router(map[string]Pinger{"postgres": check{}, "redis": check{}}), "/ready"); response.Code != http.StatusOK {
		t.Fatalf("all up: got %d", response.Code)
	}

	response := get(router(map[string]Pinger{
		"postgres": check{errors.New("dial tcp 10.1.2.3:5432: connection refused")},
		"redis":    check{},
	}), "/ready")
	body := response.Body.String()
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(body, `"postgres":"down"`) || !strings.Contains(body, `"redis":"up"`) {
		t.Fatalf("got %d %s", response.Code, body)
	}
	if strings.Contains(body, "10.1.2.3") {
		t.Fatalf("the error text leaked: %s", body)
	}
}
