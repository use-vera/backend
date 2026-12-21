// Command api serves the Vera HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/use-vera/backend/internal/admin"
	"github.com/use-vera/backend/internal/assistant"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/config"
	"github.com/use-vera/backend/internal/db"
	"github.com/use-vera/backend/internal/discovery"
	"github.com/use-vera/backend/internal/door"
	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/featured"
	"github.com/use-vera/backend/internal/feed"
	"github.com/use-vera/backend/internal/identity"
	"github.com/use-vera/backend/internal/jobs"
	"github.com/use-vera/backend/internal/messaging"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/pages"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/people"
	"github.com/use-vera/backend/internal/places"
	"github.com/use-vera/backend/internal/ratelimit"
	"github.com/use-vera/backend/internal/realtime"
	"github.com/use-vera/backend/internal/safety"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/server"
	"github.com/use-vera/backend/internal/tickets"
	"github.com/use-vera/backend/internal/together"
	"github.com/use-vera/backend/internal/uploads"
	"github.com/use-vera/backend/internal/vendors"
	"github.com/use-vera/backend/internal/wallet"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	if err := run(); err != nil {
		slog.Error("api stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, db.Options{URL: cfg.DatabaseURL, MaxConns: cfg.DBMaxConns, StatementTimeout: cfg.StatementTimeout})
	if err != nil {
		return err
	}
	defer pool.Close()

	redisOptions, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return fmt.Errorf("parsing REDIS_URL: %w", err)
	}
	cache := redis.NewClient(redisOptions)
	defer cache.Close()
	if err := cache.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("reaching Redis: %w", err)
	}

	cipher, err := secure.NewFieldCipher(cfg.FieldKey)
	if err != nil {
		return err
	}
	queue, err := jobs.NewQueue(pool, cipher)
	if err != nil {
		return err
	}

	tokens := auth.NewTokens(cfg.AccessTokenKey, cfg.AccessTokenTTL)
	revocations := identity.NewRevocations(cache, cfg.AccessTokenTTL)
	publisher := realtime.NewPublisher()
	notifyService := notify.NewService(pool, queue, publisher, cipher, notify.NewExpo(cfg.ExpoBaseURL, cfg.ExpoAccessToken))
	events.SetImageCloud(cfg.CloudinaryCloudName)
	eventsService := events.NewService(pool, events.Fees{Bps: cfg.PlatformFeeBps, FlatKobo: cfg.PlatformFeeFlatKobo})
	eventsService.SetNotifier(notifyService)
	paystackClient := paystack.New(cfg.PaystackSecretKey, cfg.PaystackBaseURL)
	walletService, err := wallet.NewService(wallet.Options{
		Pool: pool, Paystack: paystackClient, Emails: queue,
		PayoutFeeMultiple: int64(cfg.PayoutFeeMultiple), SettleAfter: cfg.SettleAfter, PayoutHold: cfg.PayoutHold,
	})
	if err != nil {
		return err
	}
	gateway := payments.NewGateway(paystackClient, pool, cipher, cfg.SavedCards)
	featuredService := featured.NewService(pool, gateway, cfg.CheckoutReturnURLs)
	featuredService.SetTeam(featured.Team{Notifier: notifyService, Emails: queue, AdminURL: cfg.AdminURL})
	vendorsService := vendors.NewService(vendors.Options{Pool: pool, Paystack: gateway, Notifier: notifyService, Emails: queue, ReturnURLs: cfg.CheckoutReturnURLs})
	// Built once tickets exists (it sends Together's tickets); the payment
	// webhook reaches it through the closure below.
	var togetherService *together.Service
	ticketsService, err := tickets.NewService(tickets.Options{
		Pool: pool, Paystack: gateway, Emails: queue, Notifier: notifyService,
		TicketKey: cfg.TicketKey, ReturnURLs: cfg.CheckoutReturnURLs, Transfers: walletService.TransferWebhook,
		Featured: featuredService.Confirm, FeaturedPrefix: featured.ReferencePrefix,
		Together:       func(ctx context.Context, txn paystack.Transaction) error { return togetherService.Confirm(ctx, txn) },
		TogetherPrefix: together.ReferencePrefix,
		Stalls:         vendorsService.Confirm, StallsPrefix: vendors.ReferencePrefix,
		StallOrders: vendorsService.ConfirmOrder, StallOrdersPrefix: vendors.OrderReferencePrefix,
	})
	if err != nil {
		return err
	}
	eventsService.SetAttendance(ticketsService.Attendance)
	togetherService = together.NewService(together.Options{
		Pool: pool, Paystack: gateway, Tickets: ticketsService, Notifier: notifyService, ReturnURLs: cfg.CheckoutReturnURLs,
	})
	identityService, err := identity.NewService(identity.Options{
		Pool: pool, Tokens: tokens, Cipher: cipher, FieldKey: cfg.FieldKey,
		Emails: queue, Revocations: revocations, RefreshTTL: cfg.RefreshTokenTTL,
		DeletionBlockers: []identity.DeletionBlockers{eventsService.HostingBlocker, ticketsService.DeletionBlockers},
	})
	if err != nil {
		return err
	}
	walletService.SetCodes(identityService)
	limiter := ratelimit.New(cache)
	togetherHandlers := together.NewHandlers(togetherService, tokens, revocations, limiter)
	identityHandlers := identity.NewHandlers(identityService, tokens, revocations, limiter)
	notifyHandlers := notify.NewHandlers(notifyService, tokens, revocations)
	peopleService := people.NewService(pool, notifyService)
	peopleHandlers := people.NewHandlers(peopleService, tokens, revocations, limiter)
	eventsHandlers := events.NewHandlers(eventsService, tokens, revocations, limiter)
	pagesHandlers := pages.NewHandlers(pages.NewService(pool, eventsService), tokens, revocations, limiter)
	ticketsHandlers := tickets.NewHandlers(ticketsService, tokens, revocations, limiter)
	walletHandlers := wallet.NewHandlers(walletService, tokens, revocations, limiter)
	guard := admin.NewGuard(pool, tokens, revocations)
	featuredHandlers := featured.NewHandlers(featuredService, tokens, revocations, limiter)
	paymentsHandlers := payments.NewHandlers(gateway, tokens, revocations, limiter)
	vendorsHandlers := vendors.NewHandlers(vendorsService, tokens, revocations, limiter)
	placesHandlers := places.NewHandlers(places.NewService(cfg.NominatimBaseURL, cfg.NominatimUserAgent), tokens, revocations, limiter)
	doorHandlers := door.NewHandlers(door.NewService(pool, cfg.TicketKey), tokens, revocations, limiter)
	discoveryHandlers := discovery.NewHandlers(discovery.NewService(pool, peopleService), tokens, revocations, limiter)

	// Sockets: one listener per instance hands published events to the
	// sockets open here.
	hub := realtime.NewHub(pool)
	messagingService := messaging.NewService(pool, notifyService, publisher)
	messagingHandlers := messaging.NewHandlers(messagingService, tokens, revocations, limiter)
	hub.Authorize("conversation", messagingService.MayFollow)
	hub.Authorize("event", messagingService.MayFollowEvent)
	uploadsService := uploads.NewService(pool, uploads.NewCloudinary(cfg.CloudinaryCloudName, cfg.CloudinaryAPIKey, cfg.CloudinaryAPISecret, cfg.CloudinaryBaseURL))
	featuredService.SetUploads(uploadsService)
	uploadsHandlers := uploads.NewHandlers(uploadsService, tokens, revocations, limiter)
	feedHandlers := feed.NewHandlers(feed.NewService(pool, uploadsService, notifyService, publisher), tokens, revocations, limiter)
	var model assistant.Model = assistant.NewOllama(cfg.OllamaBaseURL, cfg.AssistantModel, cfg.AssistantTimeout)
	if cfg.AssistantProvider == "claude" {
		model = assistant.NewClaude(cfg.AnthropicAPIKey, cfg.AssistantModel, "", cfg.AssistantTimeout)
	}
	assistantService := assistant.NewService(pool, model, assistant.NewWeather(cfg.WeatherBaseURL), cfg.AssistantDailyLimit)
	assistantHandlers := assistant.NewHandlers(assistantService, tokens, revocations, limiter)
	safetyService := safety.NewService(pool, queue, notifyService, publisher)
	safetyHandlers := safety.NewHandlers(safetyService, tokens, revocations, limiter)
	hub.Authorize("safety", safetyService.MayFollow)
	go hub.Run(ctx)
	realtimeHandlers := realtime.NewHandlers(ctx, hub, pool, cache, tokens, revocations, limiter, cfg.CORSOrigins)

	httpServer := &http.Server{
		Addr: fmt.Sprintf(":%d", cfg.Port),
		Handler: server.NewRouter(server.Deps{
			Config: cfg,
			Checks: map[string]server.Pinger{"postgres": postgresCheck{pool}, "redis": redisCheck{cache}},
			Routes: []func(chi.Router){identityHandlers.Routes, peopleHandlers.Routes, eventsHandlers.Routes, discoveryHandlers.Routes, pagesHandlers.Routes, ticketsHandlers.Routes, doorHandlers.Routes, walletHandlers.Routes, featuredHandlers.Routes, guard.Routes, featuredHandlers.TeamRoutes(guard), placesHandlers.Routes, notifyHandlers.Routes, realtimeHandlers.Routes, messagingHandlers.Routes, uploadsHandlers.Routes, feedHandlers.Routes, togetherHandlers.Routes, assistantHandlers.Routes, safetyHandlers.Routes, vendorsHandlers.Routes, paymentsHandlers.Routes},
		}),
		// Without these a slow or stalled client can hold a connection open forever.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	failed := make(chan error, 1)
	go func() {
		slog.Info("api listening", "port", cfg.Port, "env", cfg.Env)
		if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	// Let in-flight requests finish before the process exits.
	slog.Info("api shutting down", "sockets", hub.Connections())
	// Sockets have left the HTTP server, so its shutdown doesn't reach them.
	hub.Shutdown()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return httpServer.Shutdown(shutdownCtx)
}

type postgresCheck struct{ pool *pgxpool.Pool }

func (c postgresCheck) Ping(ctx context.Context) error { return c.pool.Ping(ctx) }

type redisCheck struct{ client *redis.Client }

func (c redisCheck) Ping(ctx context.Context) error { return c.client.Ping(ctx).Err() }
