// Package pgtest starts a throwaway PostgreSQL in Docker (testcontainers) with all migrations applied.
// Only test code imports it.
package pgtest

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx", used by goose
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/booking/migrations"
)

// Image matches the version used in compose.yaml.
const Image = "postgres:18.7-alpine"

// DB is a running test database.
type DB struct {
	Pool      *pgxpool.Pool
	URL       string
	container *tcpostgres.PostgresContainer
}

// Start runs a Postgres container, applies the migrations and opens a pool.
func Start(ctx context.Context) (*DB, error) {
	ctr, err := tcpostgres.Run(ctx, Image,
		tcpostgres.WithDatabase("booking_test"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		return nil, fmt.Errorf("start postgres container: %w", err)
	}
	db := &DB{container: ctr}

	db.URL, err = ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("connection string: %w", err)
	}
	if err := Migrate(ctx, db.URL); err != nil {
		db.Close()
		return nil, err
	}
	pcfg, err := pgxpool.ParseConfig(db.URL)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("parse url: %w", err)
	}
	pcfg.ConnConfig.Tracer = tracing.NewPgxTracer() // as in production: SQL spans under the request span
	db.Pool, err = pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open pool: %w", err)
	}
	return db, nil
}

// Migrate applies every embedded migration to the database at url.
func Migrate(ctx context.Context, url string) error {
	sqlDB, err := sql.Open("pgx", url)
	if err != nil {
		return fmt.Errorf("open sql db: %w", err)
	}
	defer sqlDB.Close()

	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	if err != nil {
		return fmt.Errorf("create goose provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}

// Reset deletes all data so each test starts from an empty database.
func (db *DB) Reset(ctx context.Context) error {
	_, err := db.Pool.Exec(ctx, `TRUNCATE users, refresh_tokens, venues, events, seats, orders, order_items, order_sagas, outbox_messages, inbox_messages CASCADE`)
	return err
}

// Close releases the pool and removes the container.
func (db *DB) Close() {
	if db.Pool != nil {
		db.Pool.Close()
	}
	if db.container != nil {
		_ = testcontainers.TerminateContainer(db.container)
	}
}
