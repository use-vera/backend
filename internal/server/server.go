// Package server assembles the HTTP router: the middleware every request
// passes through, in order, and the routes each milestone adds.
package server

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/config"
	"github.com/use-vera/backend/internal/httpx"
)

// Pinger is anything whose health can be checked (Postgres, Redis).
type Pinger interface {
	Ping(ctx context.Context) error
}

type Deps struct {
	Config *config.Config
	// Checks are the dependencies /ready reports on, by name.
	Checks map[string]Pinger
	// Routes are the feature packages, each mounting itself under /v2.
	Routes []func(chi.Router)
}

func NewRouter(deps Deps) http.Handler {
	cfg := deps.Config
	router := chi.NewRouter()

	// Order matters: identify the request, make failures safe, then apply
	// policy (headers, origins, size), then measure what the handler does.
	router.Use(httpx.WithRequestID)
	router.Use(httpx.ClientAddress(cfg.TrustedProxyHops))
	router.Use(httpx.Recover)
	router.Use(httpx.SecurityHeaders(cfg.Env.Deployed()))
	router.Use(httpx.CORS(cfg.CORSOrigins))
	router.Use(httpx.BodyLimit(cfg.MaxBodyBytes))
	router.Use(httpx.Metrics(httpx.Budget{SlowRequest: cfg.SlowRequest, MaxQueries: cfg.MaxQueries, MaxWriteQueries: cfg.MaxWriteQueries}))

	router.NotFound(func(w http.ResponseWriter, r *http.Request) {
		httpx.Error(w, r, apierr.NotFound("That address doesn't exist."))
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		httpx.Error(w, r, apierr.New(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "That method isn't supported here."))
	})

	// Liveness: the process is up. Says nothing about its dependencies, so a
	// database blip doesn't make the platform restart healthy servers.
	router.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// Readiness: safe to send traffic. Reports only names and up/down; error
	// text can carry hostnames and is kept to the logs.
	router.Get("/ready", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		status := http.StatusOK
		checks := make(map[string]string, len(deps.Checks))
		for name, check := range deps.Checks {
			if err := check.Ping(ctx); err != nil {
				checks[name] = "down"
				status = http.StatusServiceUnavailable
				continue
			}
			checks[name] = "up"
		}
		if status != http.StatusOK {
			httpx.Error(w, r, apierr.New(status, "NOT_READY", "The service is not ready.").WithDetails(checks))
			return
		}
		httpx.JSON(w, status, map[string]any{"status": "ready", "checks": checks})
	})

	router.Route("/v2", func(api chi.Router) {
		for _, mount := range deps.Routes {
			mount(api)
		}
	})

	return router
}
