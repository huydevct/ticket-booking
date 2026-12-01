// Command worker runs background jobs of the booking service.
//
// Today it has one job: expire pending orders whose hold time has passed and release their seats.
// Several replicas can run at once; each transaction claims a different batch (FOR UPDATE SKIP LOCKED).
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/config"
	"github.com/huydevct/ticket-booking/services/booking/internal/platform/clock"
	"github.com/huydevct/ticket-booking/services/booking/internal/platform/logx"
)

func main() {
	if err := run(); err != nil {
		slog.Error("booking-worker stopped with error", slog.Any("error", err))
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.LoadWorker()
	if err != nil {
		return err
	}
	logger := logx.New(os.Stdout, cfg.LogLevel)
	slog.SetDefault(logger)

	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	pool, err := postgres.Connect(connectCtx, cfg.DB.URL, cfg.DB.MaxConns)
	cancel()
	if err != nil {
		return err
	}
	defer pool.Close()

	expirer := app.NewOrderExpirer(postgres.NewStore(pool), clock.System{})
	logger.Info("booking-worker started", slog.Duration("interval", cfg.Interval), slog.Int("batch_size", cfg.BatchSize))

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		// The current batch always finishes: ctx only stops the loop between rounds.
		expireRound(context.WithoutCancel(ctx), expirer, cfg.BatchSize, logger)
		select {
		case <-ctx.Done():
			logger.Info("booking-worker stopped")
			return nil
		case <-ticker.C:
		}
	}
}

// expireRound drains every due order, one batch (= one transaction) at a time.
func expireRound(ctx context.Context, e *app.OrderExpirer, batch int, logger *slog.Logger) {
	total := 0
	for {
		n, err := e.ExpireDue(ctx, batch)
		if err != nil {
			logger.ErrorContext(ctx, "expire orders", slog.Any("error", err))
			return
		}
		total += n
		if n < batch {
			break
		}
	}
	if total > 0 {
		logger.InfoContext(ctx, "expired orders", slog.Int("count", total))
	}
}
