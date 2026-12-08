//go:build integration

package db_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/db"
	"github.com/use-vera/backend/internal/reqstats"
)

func open(t *testing.T, statementTimeout time.Duration) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://vera:vera@localhost:5544/vera?sslmode=disable"
	}
	pool, err := db.Open(context.Background(), db.Options{URL: url, MaxConns: 4, StatementTimeout: statementTimeout})
	if err != nil {
		t.Fatalf("opening the test database (run `make up && make migrate`): %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestQueriesAreCountedAgainstTheirRequest(t *testing.T) {
	pool := open(t, 2*time.Second)

	first, firstStats := reqstats.NewContext(context.Background())
	second, secondStats := reqstats.NewContext(context.Background())

	for i := 0; i < 3; i++ {
		if _, err := pool.Exec(first, "SELECT 1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(second, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	// Outside a request (a job, startup) nothing is counted and nothing breaks.
	if _, err := pool.Exec(context.Background(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}

	if firstStats.Queries() != 3 || secondStats.Queries() != 1 {
		t.Fatalf("counts = %d and %d, want 3 and 1", firstStats.Queries(), secondStats.Queries())
	}
	if firstStats.DBTime() <= 0 {
		t.Fatal("database time was not recorded")
	}
}

func TestAStatementOverTheTimeoutIsCancelled(t *testing.T) {
	pool := open(t, 200*time.Millisecond)

	start := time.Now()
	_, err := pool.Exec(context.Background(), "SELECT pg_sleep(3)")
	if err == nil || !strings.Contains(err.Error(), "statement timeout") {
		t.Fatalf("want a statement timeout, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("the query ran for %s; the timeout did not apply", elapsed)
	}
}

func TestTheAuditLogIsAppendOnly(t *testing.T) {
	pool := open(t, 2*time.Second)
	ctx := context.Background()
	marker := "test.append_only." + time.Now().Format("150405.000000000")

	if err := audit.Record(ctx, pool, audit.Event{
		ActorID: "6f1c1c1e-3a53-4e0e-9b0a-6d0f6c1d2a11", Action: marker,
		SubjectType: "wallet", SubjectID: "w_1", Metadata: map[string]any{"amount_kobo": 500000},
	}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	// The system acts with no signed-in user and no request.
	if err := audit.Record(ctx, pool, audit.Event{Action: marker}); err != nil {
		t.Fatalf("Record without an actor: %v", err)
	}

	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM audit_log WHERE action = $1", marker).Scan(&count); err != nil || count != 2 {
		t.Fatalf("count = %d, %v", count, err)
	}

	for label, statement := range map[string]string{
		"update":   "UPDATE audit_log SET action = 'rewritten' WHERE action = $1",
		"delete":   "DELETE FROM audit_log WHERE action = $1",
		"truncate": "TRUNCATE audit_log",
	} {
		var err error
		if label == "truncate" {
			_, err = pool.Exec(ctx, statement)
		} else {
			_, err = pool.Exec(ctx, statement, marker)
		}
		if err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%s must be refused, got %v", label, err)
		}
	}

	if err := audit.Record(ctx, pool, audit.Event{}); err == nil {
		t.Fatal("an event without an action must be rejected")
	}
}
