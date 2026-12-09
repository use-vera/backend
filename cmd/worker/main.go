// Command worker runs background jobs: emails now; reminders, payouts,
// settlement and expiring holds as their milestones land. The first backend
// ran these as timers inside every API process; here they run in one place,
// so scaling the API never runs a job twice.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/use-vera/backend/internal/config"
	"github.com/use-vera/backend/internal/db"
	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/jobs"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/secure"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("worker stopped", "error", err)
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

	// Jobs call outside services and may legitimately run longer than a
	// request, so the worker gets a longer statement timeout than the API.
	pool, err := db.Open(ctx, db.Options{URL: cfg.DatabaseURL, MaxConns: cfg.DBMaxConns, StatementTimeout: 30 * time.Second})
	if err != nil {
		return err
	}
	defer pool.Close()

	cipher, err := secure.NewFieldCipher(cfg.FieldKey)
	if err != nil {
		return err
	}

	var mailer mail.Mailer = mail.LogMailer{}
	if cfg.EmailProvider == "resend" {
		mailer = mail.NewResendMailer(cfg.ResendAPIKey, cfg.EmailFrom)
	}

	eventsService := events.NewService(pool, cfg.PlatformFeeBps)
	runner, err := jobs.NewRunner(pool, cipher, mailer, jobs.Periodic{
		Name: "extend_series", Every: 24 * time.Hour,
		Run: func(ctx context.Context) error {
			extended, err := eventsService.ExtendSeries(ctx)
			slog.Info("stored more dates for repeating events", "events", extended)
			return err
		},
	})
	if err != nil {
		return err
	}
	if err := runner.Start(ctx); err != nil {
		return err
	}
	slog.Info("worker started", "env", cfg.Env, "email_provider", cfg.EmailProvider)

	<-ctx.Done()

	// Let jobs that are mid-flight finish before exiting.
	slog.Info("worker shutting down")
	stopCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	return runner.Stop(stopCtx)
}
