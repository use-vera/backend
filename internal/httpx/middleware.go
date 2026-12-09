package httpx

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/reqstats"
	"github.com/use-vera/backend/internal/secure"
)

type contextKey string

const (
	requestIDKey contextKey = "request_id"
	clientIPKey  contextKey = "client_ip"
)

// RequestID returns the id assigned to this request, for logs and audit rows.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

// ClientIP returns the caller's address as resolved by the ClientAddress
// middleware. Rate limits and audit rows use this, never r.RemoteAddr.
func ClientIP(ctx context.Context) string {
	ip, _ := ctx.Value(clientIPKey).(string)
	return ip
}

// WithRequestID tags each request. An id sent by the client is never trusted
// as-is: it would let a caller forge log lines.
func WithRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := secure.RandomToken(12)
		if err != nil {
			id = fmt.Sprintf("t%d", time.Now().UnixNano())
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey, id)))
	})
}

// ClientAddress works out who is calling. X-Forwarded-For is a list each
// proxy appends to, and everything left of our own proxies is written by the
// caller, so the only entry that can be trusted is the one `trustedHops` from
// the right. With no proxies configured the header is ignored altogether.
func ClientAddress(trustedHops int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := remoteHost(r.RemoteAddr)

			if trustedHops > 0 {
				var chain []string
				for _, header := range r.Header.Values("X-Forwarded-For") {
					for _, part := range strings.Split(header, ",") {
						if part = strings.TrimSpace(part); part != "" {
							chain = append(chain, part)
						}
					}
				}
				if index := len(chain) - trustedHops; index >= 0 && net.ParseIP(chain[index]) != nil {
					ip = chain[index]
				}
			}

			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientIPKey, ip)))
		})
	}
}

func remoteHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// Recover turns a panic into a 500 with a generic body and logs the stack.
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			slog.ErrorContext(r.Context(), "panic in handler",
				"panic", fmt.Sprint(recovered), "stack", string(debug.Stack()),
				"method", r.Method, "path", r.URL.Path, "request_id", RequestID(r.Context()))
			Error(w, r, fmt.Errorf("panic: %v", recovered))
		}()
		next.ServeHTTP(w, r)
	})
}

// SecurityHeaders sets the headers a JSON API should always send. The API
// serves no HTML, so the content policy allows nothing at all.
func SecurityHeaders(hsts bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := w.Header()
			header.Set("X-Content-Type-Options", "nosniff")
			header.Set("X-Frame-Options", "DENY")
			header.Set("Referrer-Policy", "no-referrer")
			header.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
			header.Set("Cross-Origin-Resource-Policy", "same-site")
			header.Set("Cache-Control", "no-store")
			if hsts {
				header.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
			}
			next.ServeHTTP(w, r)
		})
	}
}

// CORS answers browsers from an exact allowlist of origins. Mobile apps send
// no Origin header and are unaffected. Credentials (cookies) are never
// allowed: the API authenticates with a bearer token only.
func CORS(allowedOrigins []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			w.Header().Add("Vary", "Origin")

			if origin != "" && slices.Contains(allowedOrigins, origin) {
				header := w.Header()
				header.Set("Access-Control-Allow-Origin", origin)
				header.Set("Access-Control-Expose-Headers", "Server-Timing, X-Request-Id, Retry-After")
				if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
					header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
					header.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key")
					header.Set("Access-Control-Max-Age", "600")
					w.WriteHeader(http.StatusNoContent)
					return
				}
			} else if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// BodyLimit caps how much of a request body is read. A handler that needs
// more (none do yet) opts in with its own limit.
func BodyLimit(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}

// Budget is what a request may cost before it is logged as over budget.
type Budget struct {
	SlowRequest time.Duration
	// MaxQueries applies to reads (GET); MaxWriteQueries to everything else.
	MaxQueries      int
	MaxWriteQueries int
}

// Metrics times every request and counts its database round trips. It adds a
// Server-Timing header and logs requests over budget, with the route pattern
// (/v2/events/{id}) rather than the raw path.
func Metrics(budget Budget) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ctx, stats := reqstats.NewContext(r.Context())
			recorder := &timingWriter{ResponseWriter: w, start: start, stats: stats, status: http.StatusOK}

			next.ServeHTTP(recorder, r.WithContext(ctx))

			elapsed := time.Since(start)
			allowed := budget.MaxWriteQueries
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				allowed = budget.MaxQueries
			}
			if elapsed < budget.SlowRequest && stats.Queries() <= allowed {
				return
			}
			// A WebSocket lasts as long as the app stays open; its length
			// says nothing about speed.
			if recorder.status == http.StatusSwitchingProtocols {
				return
			}
			route := "unmatched"
			if routeContext := chi.RouteContext(ctx); routeContext != nil && routeContext.RoutePattern() != "" {
				route = routeContext.RoutePattern()
			}
			slog.WarnContext(ctx, "request over budget",
				"method", r.Method, "route", route, "status", recorder.status,
				"ms", elapsed.Milliseconds(), "db_ms", stats.DBTime().Milliseconds(),
				"queries", stats.Queries(), "request_id", RequestID(ctx))
		})
	}
}

// timingWriter adds Server-Timing at the last moment headers can be set.
type timingWriter struct {
	http.ResponseWriter
	start       time.Time
	stats       *reqstats.Stats
	status      int
	wroteHeader bool
}

func (t *timingWriter) WriteHeader(status int) {
	if !t.wroteHeader {
		t.wroteHeader = true
		t.status = status
		t.Header().Set("Server-Timing", fmt.Sprintf(`db;dur=%.1f;desc="%d queries", total;dur=%.1f`,
			float64(t.stats.DBTime().Microseconds())/1000, t.stats.Queries(),
			float64(time.Since(t.start).Microseconds())/1000))
	}
	t.ResponseWriter.WriteHeader(status)
}

func (t *timingWriter) Write(body []byte) (int, error) {
	if !t.wroteHeader {
		t.WriteHeader(http.StatusOK)
	}
	return t.ResponseWriter.Write(body)
}

// Unwrap lets http.ResponseController reach the real writer (flush, hijack).
func (t *timingWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }
