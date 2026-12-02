// Package postgres implements the payment repositories on PostgreSQL (pgx + sqlc).
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/postgres/sqlcgen"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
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

// Repos returns repositories that run each query on the pool.
func (s *Store) Repos() app.Repositories { return newRepos(sqlcgen.New(s.pool)) }

// Do implements app.UnitOfWork.
func (s *Store) Do(ctx context.Context, fn func(ctx context.Context, repos app.Repositories) error) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(ctx, newRepos(sqlcgen.New(tx)))
	})
	// Deferred constraint triggers (ledger balance) fire at COMMIT, outside fn.
	return mapErr(err, "transaction")
}

func newRepos(q *sqlcgen.Queries) app.Repositories {
	return app.Repositories{Payments: paymentRepo{q}, Ledger: ledgerRepo{q}}
}

// PostgreSQL error codes, see https://www.postgresql.org/docs/current/errcodes-appendix.html
const (
	pgUniqueViolation = "23505"
	pgCheckViolation  = "23514"
)

// mapErr translates driver errors; resource names the entity for not-found errors.
func mapErr(err error, resource string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NotFound(resource)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == pgUniqueViolation && pgErr.ConstraintName == "ledger_transactions_payment_id_kind_key":
			return app.ErrAlreadyPosted
		case pgErr.Code == pgCheckViolation && pgErr.ConstraintName == "ledger_transaction_balanced":
			return fmt.Errorf("%w: %s", domain.ErrUnbalanced, pgErr.Message)
		}
	}
	var derr *domain.Error
	if errors.As(err, &derr) || errors.Is(err, app.ErrAlreadyPosted) || errors.Is(err, app.ErrNotPending) {
		return err // already translated inside the transaction
	}
	return fmt.Errorf("%s: %w", resource, err)
}
