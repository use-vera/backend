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
	"github.com/use-vera/backend/internal/featured"
	"github.com/use-vera/backend/internal/feed"
	"github.com/use-vera/backend/internal/jobs"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/notify"
	"github.com/use-vera/backend/internal/payments"
	"github.com/use-vera/backend/internal/paystack"
	"github.com/use-vera/backend/internal/realtime"
	"github.com/use-vera/backend/internal/safety"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/tickets"
	"github.com/use-vera/backend/internal/together"
	"github.com/use-vera/backend/internal/uploads"
	"github.com/use-vera/backend/internal/vendors"
	"github.com/use-vera/backend/internal/wallet"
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

	queue, err := jobs.NewQueue(pool, cipher)
	if err != nil {
		return err
	}
	notifyService := notify.NewService(pool, queue, realtime.NewPublisher(), cipher, notify.NewExpo(cfg.ExpoBaseURL, cfg.ExpoAccessToken))
	eventsService := events.NewService(pool, events.Fees{Bps: cfg.PlatformFeeBps, FlatKobo: cfg.PlatformFeeFlatKobo})
	eventsService.SetNotifier(notifyService)
	paystackClient := paystack.New(cfg.PaystackSecretKey, cfg.PaystackBaseURL)
	gateway := payments.NewGateway(paystackClient, pool, cipher, cfg.SavedCards)
	ticketsService, err := tickets.NewService(tickets.Options{
		Pool: pool, Paystack: gateway,
		TicketKey: cfg.TicketKey, ReturnURLs: cfg.CheckoutReturnURLs, Emails: queue, Notifier: notifyService,
	})
	if err != nil {
		return err
	}
	featuredService := featured.NewService(pool, gateway, cfg.CheckoutReturnURLs)
	featuredService.SetTeam(featured.Team{Notifier: notifyService, Emails: queue, AdminURL: cfg.AdminURL})
	vendorsService := vendors.NewService(vendors.Options{Pool: pool, Paystack: gateway, Notifier: notifyService, Emails: queue, ReturnURLs: cfg.CheckoutReturnURLs})
	walletService, err := wallet.NewService(wallet.Options{
		Pool: pool, Paystack: paystackClient, Emails: queue,
		PayoutFeeMultiple: int64(cfg.PayoutFeeMultiple), SettleAfter: cfg.SettleAfter, PayoutHold: cfg.PayoutHold,
	})
	if err != nil {
		return err
	}
	togetherService := together.NewService(together.Options{
		Pool: pool, Paystack: gateway, Tickets: ticketsService, Notifier: notifyService, ReturnURLs: cfg.CheckoutReturnURLs, SettleAfter: cfg.SettleAfter,
	})
	uploadsService := uploads.NewService(pool, uploads.NewCloudinary(cfg.CloudinaryCloudName, cfg.CloudinaryAPIKey, cfg.CloudinaryAPISecret, cfg.CloudinaryBaseURL))
	feedService := feed.NewService(pool, uploadsService, notifyService, realtime.NewPublisher())
	every := func(name string, interval time.Duration, run func(context.Context) (int, error), message string) jobs.Periodic {
		return jobs.Periodic{Name: name, Every: interval, Run: func(ctx context.Context) error {
			done, err := run(ctx)
			if done > 0 {
				slog.Info(message, "count", done)
			}
			return err
		}}
	}
	safetyService := safety.NewService(pool, queue, notifyService, realtime.NewPublisher())
	runner, err := jobs.NewRunner(pool, cipher, mailer, notifyService, safetyService,
		// Scores open emergencies again as their reports age, and sends any alert the job missed.
		every("watch_emergencies", 15*time.Second, safetyService.Tick, "sent emergency messages"),
		every("send_reminders", time.Minute, notifyService.SendReminders, "sent event reminders"),
		every("delete_old_notifications", time.Hour, notifyService.Cleanup, "deleted old notifications"),
		every("delete_old_posts", time.Hour, feedService.Cleanup, "deleted feed posts past 14 days"),
		every("delete_stale_uploads", 6*time.Hour, uploadsService.Cleanup, "forgot unused upload permissions"),
		every("empty_cloudinary_trash", 10*time.Minute, uploadsService.EmptyTrash, "deleted files from Cloudinary"),
		every("together_refunds", 5*time.Minute, togetherService.SendRefunds, "refunded Together paybacks"),
		every("settle_paybacks", 5*time.Minute, togetherService.SettlePaybacks, "made Together paybacks available"),
		every("tell_followers", time.Minute, eventsService.TellFollowers, "told followers about new events"),
		every("send_ticket_codes", time.Minute, ticketsService.SendTicketCodes, "emailed entry codes before the doors"),
		every("send_receipts", time.Minute, ticketsService.SendReceipts, "sent receipts"),
		every("notify_waitlists", time.Minute, ticketsService.NotifyWaitlists, "told waitlists seats are back"),
		every("notify_waitlist_resales", time.Minute, ticketsService.NotifyWaitlistResales, "told waitlists about resale tickets"),
		every("notify_saved_resales", time.Minute, ticketsService.NotifySavedResales, "told savers of sold-out events about resale tickets"),
		every("send_refunds", time.Minute, ticketsService.SendRefunds, "sent refunds to Paystack"),
		every("send_event_updates", time.Minute, ticketsService.SendEventUpdates, "emailed event updates"),
		every("settle_wallets", 5*time.Minute, walletService.Settle, "made money from finished dates available"),
		every("send_withdrawals", time.Minute, walletService.SendWithdrawals, "handled withdrawals"),
		every("expire_featured", time.Minute, featuredService.ExpireHolds, "released unpaid featured days"),
		every("ads_told", 10*time.Minute, featuredService.TellOrganizers, "told organizers about their promotions"),
		every("return_unshown_banners", 10*time.Minute, featuredService.ReturnUnshown, "refunding banners that never ran"),
		every("featured_refunds", 5*time.Minute, featuredService.SendRefunds, "refunded late featured payments"),
		every("expire_stall_holds", time.Minute, vendorsService.ExpireHolds, "released unpaid stall holds"),
		every("expire_stalls", 5*time.Minute, vendorsService.ExpireStalls, "closed stall invitations past their pay-by date"),
		every("stall_reminders", 5*time.Minute, vendorsService.SendPayByReminders, "reminded vendors to accept or pay"),
		every("close_called_off_stalls", 5*time.Minute, vendorsService.CloseCalledOffEvents, "closed stalls at called-off events"),
		every("stall_refunds", 5*time.Minute, vendorsService.SendRefunds, "refunded stall fees"),
		every("forget_card_requests", time.Hour, gateway.ForgetOldRequests, "dropped old requests to save a card"),
		every("expire_stall_orders", time.Minute, vendorsService.ExpireOrders, "released unpaid stall orders"),
		every("close_unserved_orders", 5*time.Minute, vendorsService.CloseUnserved, "refunded stall orders that weren't served"),
		every("stall_order_refunds", time.Minute, vendorsService.SendOrderRefunds, "refunded stall orders"),
		every("settle_stall_orders", 5*time.Minute, vendorsService.SettleOrders(cfg.SettleAfter), "made stall sales available"),
		every("settle_stall_fees", 5*time.Minute, vendorsService.SettleFees(cfg.SettleAfter), "made stall fees available"),
		jobs.Periodic{
			// Seats held by checkouts that ran out of time go back on sale.
			Name: "expire_holds", Every: time.Minute,
			Run: func(ctx context.Context) error {
				released, err := ticketsService.ExpireHolds(ctx)
				if released > 0 {
					slog.Info("released seats from expired checkouts", "orders", released)
				}
				return err
			},
		}, jobs.Periodic{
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
