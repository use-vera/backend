// Command admin says who may use Vera's admin. The person needs a Vera
// account first.
//
//	admin list
//	admin grant ada@example.com
//	admin revoke ada@example.com
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/config"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "admin:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := config.LoadDotEnv(".env"); err != nil {
		return fmt.Errorf("reading .env: %w", err)
	}
	if os.Getenv("DATABASE_URL") == "" {
		return errors.New("DATABASE_URL is required (set it in .env or the environment)")
	}
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	defer pool.Close()

	switch {
	case len(args) == 1 && args[0] == "list":
		return list(ctx, pool)
	case len(args) == 2 && (args[0] == "grant" || args[0] == "revoke"):
		return set(ctx, pool, strings.TrimSpace(args[1]), args[0] == "grant")
	}
	return errors.New("use: admin list | admin grant <email> | admin revoke <email>")
}

func list(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, "SELECT full_name, email FROM users WHERE is_admin AND deleted_at IS NULL ORDER BY full_name")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, email string
		if err := rows.Scan(&name, &email); err != nil {
			return err
		}
		fmt.Printf("%s <%s>\n", name, email)
	}
	return rows.Err()
}

func set(ctx context.Context, pool *pgxpool.Pool, email string, on bool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var id, name string
	err = tx.QueryRow(ctx, "UPDATE users SET is_admin = $2, updated_at = now() WHERE email = $1 AND deleted_at IS NULL RETURNING id, full_name", email, on).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("nobody has a Vera account with %s yet: they sign up first", email)
	}
	if err != nil {
		return err
	}
	action := "admin.revoked"
	if on {
		action = "admin.granted"
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: action, SubjectType: "user", SubjectID: id}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if on {
		fmt.Printf("%s can use the admin.\n", name)
	} else {
		fmt.Printf("%s can't use the admin any more.\n", name)
	}
	return nil
}
