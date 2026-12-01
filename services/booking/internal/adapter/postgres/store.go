// Package postgres implements the app repositories on PostgreSQL using pgx and sqlc-generated queries.
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres/sqlcgen"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// Connect opens a connection pool and verifies connectivity.
func Connect(ctx context.Context, url string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// Store gives access to repositories bound to the pool or to a transaction.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Repos returns repositories that run each query on the pool (no shared transaction).
func (s *Store) Repos() app.Repositories { return newRepos(sqlcgen.New(s.pool)) }

// Do implements app.UnitOfWork.
func (s *Store) Do(ctx context.Context, fn func(ctx context.Context, repos app.Repositories) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(ctx, newRepos(sqlcgen.New(tx)))
	})
}

func newRepos(q *sqlcgen.Queries) app.Repositories {
	return app.Repositories{
		Users:         userRepo{q},
		RefreshTokens: refreshTokenRepo{q},
		Venues:        venueRepo{q},
		Events:        eventRepo{q},
		Seats:         seatRepo{q},
		Orders:        orderRepo{q},
	}
}

// PostgreSQL error codes, see https://www.postgresql.org/docs/current/errcodes-appendix.html
const (
	pgUniqueViolation     = "23505"
	pgForeignKeyViolation = "23503"
	pgDeadlockDetected    = "40P01"
	pgSerializationFail   = "40001"
	pgLockNotAvailable    = "55P03"
)

// conflictMessages maps unique constraint names to client-safe messages.
var conflictMessages = map[string]string{
	"users_email_key":          "email is already registered",
	"seats_event_position_key": "one or more seats already exist for this event",
}

// mapErr translates driver errors into domain errors; resource names the entity for not-found errors.
func mapErr(err error, resource string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NotFound(resource)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgUniqueViolation:
			if pgErr.ConstraintName == "orders_user_idempotency_key" {
				return app.ErrIdempotencyKeyUsed
			}
			if msg, ok := conflictMessages[pgErr.ConstraintName]; ok {
				return domain.Conflict(msg)
			}
			return domain.Conflict(resource + " already exists")
		case pgForeignKeyViolation:
			return domain.Conflict(resource + " references a missing or in-use resource")
		case pgDeadlockDetected, pgSerializationFail, pgLockNotAvailable:
			// Postgres aborted our transaction to resolve contention; the client can simply retry.
			return domain.Conflict("the request conflicted with a concurrent one; please retry")
		}
	}
	return fmt.Errorf("%s: %w", resource, err)
}
