// Package admin decides who may use the admin: Vera's own team. It's a
// switch on their account (users.is_admin), set with cmd/admin and never
// through the API, and checked in the database on every request, so taking
// it away works at once.
package admin

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/httpx"
)

var errNotAdmin = apierr.New(http.StatusForbidden, "NOT_ADMIN", "This account can't use the admin.")

// Member is someone on the team.
type Member struct {
	ID       string `json:"id"`
	FullName string `json:"fullName"`
	Email    string `json:"email"`
}

// Guard lets only the team through.
type Guard struct {
	pool     *pgxpool.Pool
	tokens   *auth.Tokens
	sessions auth.SessionChecker
}

func NewGuard(pool *pgxpool.Pool, tokens *auth.Tokens, sessions auth.SessionChecker) *Guard {
	return &Guard{pool: pool, tokens: tokens, sessions: sessions}
}

type memberKey struct{}

// Require is for a router group: signed in, and on the team.
func (g *Guard) Require(r chi.Router) {
	r.Use(auth.Require(g.tokens, g.sessions), g.check)
}

func (g *Guard) check(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, _ := auth.From(r.Context())
		var member Member
		err := g.pool.QueryRow(r.Context(), "SELECT id, full_name, email FROM users WHERE id = $1 AND is_admin AND deleted_at IS NULL", principal.UserID).
			Scan(&member.ID, &member.FullName, &member.Email)
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, r, errNotAdmin)
			return
		}
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		// What the team sees and does is never kept by anything in between.
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), memberKey{}, member)))
	})
}

// From is who on the team is asking. Only behind Require.
func From(ctx context.Context) Member {
	member, _ := ctx.Value(memberKey{}).(Member)
	return member
}

// Routes is who am I, for the admin to know it may show itself.
func (g *Guard) Routes(router chi.Router) {
	router.Group(func(r chi.Router) {
		g.Require(r)
		r.Get("/admin/me", func(w http.ResponseWriter, r *http.Request) {
			httpx.JSON(w, http.StatusOK, map[string]any{"user": From(r.Context())})
		})
	})
}
