// Package reqstats counts the database work done on behalf of one request.
//
// The HTTP layer puts a Stats in the request context; the database tracer
// adds to it. The counts feed the Server-Timing header, the slow-request log
// and the query-budget tests.
package reqstats

import (
	"context"
	"sync/atomic"
	"time"
)

type Stats struct {
	queries atomic.Int64
	dbNanos atomic.Int64
}

func (s *Stats) AddQuery(elapsed time.Duration) {
	s.queries.Add(1)
	s.dbNanos.Add(int64(elapsed))
}

func (s *Stats) Queries() int          { return int(s.queries.Load()) }
func (s *Stats) DBTime() time.Duration { return time.Duration(s.dbNanos.Load()) }

type contextKey struct{}

func NewContext(ctx context.Context) (context.Context, *Stats) {
	stats := &Stats{}
	return context.WithValue(ctx, contextKey{}, stats), stats
}

// From returns the request's Stats, or nil outside a request (jobs, startup).
func From(ctx context.Context) *Stats {
	stats, _ := ctx.Value(contextKey{}).(*Stats)
	return stats
}
