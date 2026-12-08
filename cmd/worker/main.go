// Command worker runs background jobs: reminders, payouts, settlement,
// expiring holds. The first backend ran these as timers inside every API
// process; here they run in one place, so scaling the API never runs a job
// twice. The job queue arrives with the first milestone that needs one.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/use-vera/backend/internal/config"
	"github.com/use-vera/backend/internal/db"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	cfg, err := config.Load()
	if err != nil {
		slog.Error("worker stopped", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, db.Options{URL: cfg.DatabaseURL, MaxConns: cfg.DBMaxConns, StatementTimeout: cfg.StatementTimeout})
	if err != nil {
		slog.Error("worker stopped", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	slog.Info("worker started; no jobs registered yet", "env", cfg.Env)
	<-ctx.Done()
	slog.Info("worker shutting down")
}
