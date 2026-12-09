// Package ratelimit counts attempts in Redis, so a limit holds across every
// server instance rather than per process.
package ratelimit

import (
	"context"
	"net/http"
	"net/netip"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/httpx"
)

// One round trip: count the attempt and start the window if it is the first.
// Doing both in a script means a crash can't leave a counter with no expiry.
var window = redis.NewScript(`
local count = redis.call("INCR", KEYS[1])
if count == 1 then
  redis.call("PEXPIRE", KEYS[1], ARGV[1])
end
return { count, redis.call("PTTL", KEYS[1]) }
`)

type Limiter struct {
	redis redis.Scripter
}

func New(client redis.Scripter) *Limiter { return &Limiter{redis: client} }

type Result struct {
	Allowed    bool
	Remaining  int
	RetryAfter time.Duration
}

// Rule is a named limit: `Max` attempts per `Per`.
type Rule struct {
	Name string
	Max  int
	Per  time.Duration
}

// Allow records one attempt against key and reports whether it is within the rule.
func (l *Limiter) Allow(ctx context.Context, rule Rule, key string) (Result, error) {
	values, err := window.Run(ctx, l.redis, []string{"rl:" + rule.Name + ":" + key}, rule.Per.Milliseconds()).Int64Slice()
	if err != nil {
		return Result{}, err
	}
	count, ttl := int(values[0]), time.Duration(values[1])*time.Millisecond
	if count > rule.Max {
		return Result{Allowed: false, RetryAfter: ttl}, nil
	}
	return Result{Allowed: true, Remaining: rule.Max - count}, nil
}

// ByIP limits a route per caller address.
//
// If Redis can't be reached the request is refused, not waved through: these
// limits guard sign-in, codes and payments, where an outage must not become
// an open door for guessing.
func (l *Limiter) ByIP(rule Rule) func(http.Handler) http.Handler {
	return l.Middleware(rule, func(r *http.Request) string { return Network(httpx.ClientIP(r.Context())) })
}

// Network is the address a limit counts against. An IPv6 network hands out
// a whole /64 to one customer, so each address in it would otherwise get
// its own allowance; IPv4 addresses count as themselves.
func Network(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Is4() || addr.Is4In6() {
		return ip
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return prefix.String()
}

// Middleware limits a route by whatever key keyOf returns (an address, an
// account id, an email). An empty key skips the limit.
func (l *Limiter) Middleware(rule Rule, keyOf func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := keyOf(r)
			if key == "" {
				next.ServeHTTP(w, r)
				return
			}

			result, err := l.Allow(r.Context(), rule, key)
			if err != nil {
				httpx.Error(w, r, apierr.New(http.StatusServiceUnavailable, "UNAVAILABLE", "Try again in a moment."))
				return
			}
			if !result.Allowed {
				seconds := int(result.RetryAfter.Seconds()) + 1
				httpx.Error(w, r, apierr.TooManyRequests(seconds))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
