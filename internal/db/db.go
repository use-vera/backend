// Package db opens the Postgres pool every feature package shares.
package db

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/reqstats"
)

type Options struct {
	URL              string
	MaxConns         int32
	StatementTimeout time.Duration
}

// Open connects and checks the database is reachable.
func Open(ctx context.Context, options Options) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(options.URL)
	if err != nil {
		return nil, fmt.Errorf("db: parsing DATABASE_URL: %w", err)
	}

	config.MaxConns = options.MaxConns
	config.MaxConnIdleTime = 5 * time.Minute
	config.MaxConnLifetime = time.Hour
	config.ConnConfig.Tracer = queryCounter{}
	// The server cancels any statement that runs longer than this, so one bad
	// query can't hold a connection and stall everyone behind it.
	config.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(options.StatementTimeout.Milliseconds(), 10)
	config.ConnConfig.RuntimeParams["application_name"] = "vera-api"

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("db: opening pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db: reaching Postgres: %w", err)
	}
	return pool, nil
}

// queryCounter charges each query to the request that ran it. The count is
// what keeps the "three queries per request" budget honest.
type queryCounter struct{}

type queryStartKey struct{}

func (queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, queryStartKey{}, time.Now())
}

func (queryCounter) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	stats := reqstats.From(ctx)
	if stats == nil {
		return
	}
	if start, ok := ctx.Value(queryStartKey{}).(time.Time); ok {
		stats.AddQuery(time.Since(start))
	}
}
