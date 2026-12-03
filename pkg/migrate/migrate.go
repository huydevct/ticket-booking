// Package migrate applies a service's embedded goose migrations. It is used by the services'
// `migrate` command (a Kubernetes Job before each rollout) and by their integration tests, so
// both apply exactly the same files the same way.
package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx", used by goose
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/huydevct/ticket-booking/pkg/logx"
)

// Up applies every pending migration of fsys to the database at url and returns the versions it
// applied. A PostgreSQL session advisory lock serializes concurrent runs (two Jobs, a Job and a
// developer): the second waits up to 5 minutes, then finds nothing left to do.
func Up(ctx context.Context, url string, fsys fs.FS) ([]int64, error) {
	db, err := sql.Open("pgx", url)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return nil, fmt.Errorf("create migration lock: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, fsys, goose.WithSessionLocker(locker))
	if err != nil {
		return nil, fmt.Errorf("create goose provider: %w", err)
	}
	results, err := provider.Up(ctx)
	if err != nil {
		return nil, fmt.Errorf("apply migrations: %w", err)
	}
	applied := make([]int64, 0, len(results))
	for _, r := range results {
		applied = append(applied, r.Source.Version)
	}
	return applied, nil
}

// Main is the whole `migrate` command of a service: it reads DATABASE_URL (and LOG_LEVEL), waits up
// to MIGRATE_WAIT (default 60s) for the database to accept connections — on Kubernetes the Job may
// start before PostgreSQL is ready — applies the migrations and returns the process exit code.
func Main(service string, fsys fs.FS) int {
	var level slog.Level
	if err := level.UnmarshalText([]byte(os.Getenv("LOG_LEVEL"))); err != nil {
		level = slog.LevelInfo
	}
	logger := logx.New(os.Stdout, level)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	url := os.Getenv("DATABASE_URL")
	if url == "" {
		logger.Error("DATABASE_URL: required environment variable is not set")
		return 2
	}
	_ = os.Unsetenv("DATABASE_URL")
	wait := 60 * time.Second
	if v := os.Getenv("MIGRATE_WAIT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			logger.Error("MIGRATE_WAIT: invalid duration", slog.String("value", v))
			return 2
		}
		wait = d
	}

	if err := waitForDatabase(ctx, url, wait, logger); err != nil {
		logger.Error("database not reachable", slog.String("service", service), slog.Any("error", err))
		return 1
	}
	start := time.Now()
	applied, err := Up(ctx, url, fsys)
	if err != nil {
		logger.Error("migration failed", slog.String("service", service), slog.Any("error", err))
		return 1
	}
	logger.Info("migrations applied", slog.String("service", service), slog.Any("versions", applied),
		slog.Duration("took", time.Since(start)))
	return 0
}

func waitForDatabase(ctx context.Context, url string, wait time.Duration, logger *slog.Logger) error {
	db, err := sql.Open("pgx", url)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		pingCtx, cancelPing := context.WithTimeout(ctx, 3*time.Second)
		err := db.PingContext(pingCtx)
		cancelPing()
		if err == nil {
			return nil
		}
		logger.InfoContext(ctx, "waiting for the database", slog.Any("error", err))
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}
