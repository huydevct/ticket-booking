// Package postgres implements the payment repositories on PostgreSQL (pgx + sqlc).
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/huydevct/ticket-booking/pkg/dbx"
	"github.com/huydevct/ticket-booking/pkg/outbox"
	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/messaging"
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
	// Give up on a vanished database in seconds, not minutes (failover, deleted pod).
	dbx.Harden(cfg)
	cfg.ConnConfig.Tracer = tracing.NewPgxTracer() // a span per query, COPY and pool wait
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
	pool   *pgxpool.Pool
	outbox outbox.Writer
}

// NewStore returns a Store backed by pool; now timestamps outbox messages.
func NewStore(pool *pgxpool.Pool, now func() time.Time) *Store {
	return &Store{pool: pool, outbox: outbox.Writer{Source: "payment", Now: now}}
}

// Repos returns repositories that run each query on the pool. Events are only available in Do.
func (s *Store) Repos() app.Repositories {
	r := newRepos(sqlcgen.New(s.pool))
	r.Events = noTx{}
	return r
}

// Do implements app.UnitOfWork.
func (s *Store) Do(ctx context.Context, fn func(ctx context.Context, repos app.Repositories) error) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		r := newRepos(sqlcgen.New(tx))
		r.Events = messaging.NewEventWriter(s.outbox, tx)
		return fn(ctx, r)
	})
	// Deferred constraint triggers (ledger balance) fire at COMMIT, outside fn.
	return mapErr(err, "transaction")
}

func newRepos(q *sqlcgen.Queries) app.Repositories {
	return app.Repositories{Payments: paymentRepo{q}, Ledger: ledgerRepo{q}}
}

// noTx stands in for the transaction-only ports outside a transaction.
type noTx struct{}

func (noTx) Publish(context.Context, domain.Payment) error {
	return errors.New("payment events can only be published inside a transaction (UnitOfWork.Do)")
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
