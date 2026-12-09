package ratelimit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/use-vera/backend/internal/httpx"
)

func newLimiter(t *testing.T) (*Limiter, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	return New(client), server
}

func TestAllowCountsPerKeyAndResetsAfterTheWindow(t *testing.T) {
	limiter, server := newLimiter(t)
	rule := Rule{Name: "signin", Max: 3, Per: time.Minute}
	ctx := context.Background()

	for attempt := 1; attempt <= 3; attempt++ {
		result, err := limiter.Allow(ctx, rule, "1.2.3.4")
		if err != nil || !result.Allowed || result.Remaining != 3-attempt {
			t.Fatalf("attempt %d: %+v %v", attempt, result, err)
		}
	}

	blocked, _ := limiter.Allow(ctx, rule, "1.2.3.4")
	if blocked.Allowed || blocked.RetryAfter <= 0 || blocked.RetryAfter > time.Minute {
		t.Fatalf("4th attempt should be blocked with a retry time: %+v", blocked)
	}
	if other, _ := limiter.Allow(ctx, rule, "5.6.7.8"); !other.Allowed {
		t.Fatal("another caller must not be affected")
	}

	server.FastForward(61 * time.Second)
	if again, _ := limiter.Allow(ctx, rule, "1.2.3.4"); !again.Allowed {
		t.Fatal("the limit should reset after the window")
	}
}

func limited(limiter *Limiter, rule Rule) http.Handler {
	return httpx.ClientAddress(0)(limiter.ByIP(rule)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
}

func TestMiddlewareBlocksWithRetryAfter(t *testing.T) {
	limiter, _ := newLimiter(t)
	handler := limited(limiter, Rule{Name: "code", Max: 2, Per: time.Minute})

	var last *httptest.ResponseRecorder
	for i := 0; i < 3; i++ {
		last = httptest.NewRecorder()
		handler.ServeHTTP(last, httptest.NewRequest(http.MethodPost, "/", nil))
	}
	if last.Code != http.StatusTooManyRequests || last.Header().Get("Retry-After") == "" {
		t.Fatalf("got %d, Retry-After %q", last.Code, last.Header().Get("Retry-After"))
	}
}

func TestMiddlewareFailsClosedWhenRedisIsDown(t *testing.T) {
	limiter, server := newLimiter(t)
	handler := limited(limiter, Rule{Name: "code", Max: 2, Per: time.Minute})
	server.Close()

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("an outage must not disable the limit: got %d", recorder.Code)
	}
}

func TestNetworkGroupsIPv6(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.9":           "203.0.113.9",
		"2001:db8:1:2:aaaa::1":  "2001:db8:1:2::/64",
		"2001:db8:1:2:bbbb::ff": "2001:db8:1:2::/64",
		"::ffff:203.0.113.9":    "::ffff:203.0.113.9",
		"not an address":        "not an address",
	} {
		if got := Network(in); got != want {
			t.Errorf("Network(%q) = %q, want %q", in, got, want)
		}
	}
}
