//go:build integration

package jobs_test

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/use-vera/backend/internal/db"
	"github.com/use-vera/backend/internal/jobs"
	"github.com/use-vera/backend/internal/mail"
	"github.com/use-vera/backend/internal/secure"
)

type inbox chan mail.Message

func (i inbox) Send(_ context.Context, message mail.Message) error {
	i <- message
	return nil
}

func TestAQueuedEmailIsSealedAtRestAndDeliveredByTheWorker(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://vera:vera@localhost:5544/vera?sslmode=disable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := db.Open(ctx, db.Options{URL: url, MaxConns: 8, StatementTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("opening the test database (run `make up && make migrate`): %v", err)
	}
	defer pool.Close()

	key := make([]byte, 32)
	rand.Read(key)
	cipher, _ := secure.NewFieldCipher(key)

	queue, err := jobs.NewQueue(pool, cipher)
	if err != nil {
		t.Fatal(err)
	}

	recipient, _ := secure.RandomCode(8)
	recipient = strings.ToLower(recipient) + "@example.com"
	message := mail.SignInCode(recipient, "483920", 10)

	// A job queued in a transaction that rolls back must never run.
	abandoned, _ := pool.Begin(ctx)
	if err := queue.EnqueueEmail(ctx, abandoned, mail.SignInCode(recipient, "111111", 10)); err != nil {
		t.Fatal(err)
	}
	abandoned.Rollback(ctx)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.EnqueueEmail(ctx, tx, message); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// What sits in the jobs table reveals neither the code nor the recipient.
	var stored string
	if err := pool.QueryRow(ctx, "SELECT args::text FROM river_job WHERE kind = 'send_email' ORDER BY id DESC LIMIT 1").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "483920") || strings.Contains(stored, recipient) {
		t.Fatalf("the job payload is readable in the database: %s", stored)
	}

	delivered := make(inbox, 8)
	runner, err := jobs.NewRunner(pool, cipher, delivered, noPush{}, noAlerts{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer runner.Stop(ctx)

	for {
		select {
		case got := <-delivered:
			if got.To != recipient {
				continue // an email left over from another test run
			}
			if !strings.Contains(got.Text, "483920") {
				t.Fatalf("delivered the wrong email: %q", got.Text)
			}
			return
		case <-ctx.Done():
			t.Fatal("the worker never delivered the email")
		}
	}
}

type noPush struct{}

func (noPush) Deliver(context.Context, []string) error { return nil }

type noAlerts struct{}

func (noAlerts) SendAlert(context.Context, string) error { return nil }
