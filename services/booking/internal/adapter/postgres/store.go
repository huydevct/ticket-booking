// Package postgres implements the app repositories on PostgreSQL using pgx and sqlc-generated queries.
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
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/messaging"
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

// NewStore returns a Store backed by pool. Outbox messages are stamped with now.
func NewStore(pool *pgxpool.Pool, now func() time.Time) *Store {
	return &Store{pool: pool, outbox: outbox.Writer{Source: "booking", Now: now}}
}

// Repos returns repositories that run each query on the pool (no shared transaction).
// PaymentCommands and Inbox fail here: they only make sense inside a transaction.
func (s *Store) Repos() app.Repositories {
	r := newRepos(sqlcgen.New(s.pool))
	r.PaymentCommands, r.Inbox = noTx{}, noTx{}
	r.Seats = seatRepo{q: sqlcgen.New(s.pool), events: noTx{}}
	return r
}

// Do implements app.UnitOfWork.
func (s *Store) Do(ctx context.Context, fn func(ctx context.Context, repos app.Repositories) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		r := newRepos(sqlcgen.New(tx))
		r.PaymentCommands = messaging.NewCommandWriter(s.outbox, tx)
		r.Inbox = inbox{db: tx, now: s.outbox.Now}
		r.Seats = seatRepo{q: sqlcgen.New(tx), events: messaging.NewSeatEventWriter(s.outbox, tx)}
		return fn(ctx, r)
	})
}

func newRepos(q *sqlcgen.Queries) app.Repositories {
	return app.Repositories{
		Users:         userRepo{q},
		RefreshTokens: refreshTokenRepo{q},
		Venues:        venueRepo{q},
		Events:        eventRepo{q},
		Seats:         seatRepo{q: q, events: noTx{}},
		Orders:        orderRepo{q},
		Sagas:         sagaRepo{q},
	}
}

// noTx stands in for the transaction-only ports outside a transaction.
type noTx struct{}

var errNoTx = errors.New("outbox and inbox can only be used inside a transaction (UnitOfWork.Do)")

func (noTx) RequestCharge(context.Context, domain.Order) error         { return errNoTx }
func (noTx) RequestRefund(context.Context, domain.Order, string) error { return errNoTx }

// Publish refuses seat status changes outside a transaction: their event could not be published
// atomically with them.
func (noTx) Publish(_ context.Context, changes []domain.SeatState) error {
	if len(changes) == 0 {
		return nil
	}
	return errNoTx
}

func (noTx) Claim(context.Context, string, string) (bool, error) { return false, errNoTx }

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
