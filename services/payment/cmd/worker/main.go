// Command worker runs the background jobs of the payment service:
//   - consume booking's commands (ChargeRequested, RefundRequested) — the payment side of the
//     checkout saga; replicas share the partitions (consumer group)
//   - relay the transactional outbox (payment events) to Kafka — one active relay (advisory lock)
//   - reconcile with the bank every RECONCILE_INTERVAL: settle payments whose outcome was unknown,
//     compare with the bank, check the ledger
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huydevct/ticket-booking/pkg/admin"
	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/migrate"
	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/payment/internal/config"
	"github.com/huydevct/ticket-booking/services/payment/internal/server"
	"github.com/huydevct/ticket-booking/services/payment/migrations"
)

func main() {
	if err := run(); err != nil {
		slog.Error("payment-worker stopped with error", slog.Any("error", err))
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
	shutdownTracing, err := tracing.Setup(ctx, "payment-worker")
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	pool, err := postgres.Connect(connectCtx, cfg.DB.URL, cfg.DB.MaxConns)
	cancel()
	if err != nil {
		return err
	}
	defer pool.Close()

	producer, err := kafkax.NewProducer(server.KafkaConfig(cfg.Kafka))
	if err != nil {
		return err
	}
	defer producer.Close()

	reg := admin.NewRegistry()
	bankClient, err := server.NewBank(cfg.Bank, reg, logger)
	if err != nil {
		return err
	}
	worker, err := server.NewWorker(server.WorkerDeps{
		Config: cfg, Pool: pool, Bank: bankClient, Producer: producer,
		Clock: clock.System{}, Logger: logger, Registry: reg,
	})
	if err != nil {
		return err
	}

	schemaReady, err := migrate.SchemaCheck(migrations.FS, pool)
	if err != nil {
		return err
	}
	adminSrv := &http.Server{Addr: cfg.AdminAddr, Handler: admin.Handler(reg, func(ctx context.Context) error {
		if err := schemaReady(ctx); err != nil { // also pings the database
			return err
		}
		return kafkax.Ping(ctx, producer)
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := adminSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			logger.Error("admin server stopped", slog.Any("error", err))
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = adminSrv.Shutdown(shutdownCtx)
	}()

	ensureCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	if err := kafkax.EnsureTopics(ensureCtx, server.KafkaConfig(cfg.Kafka), server.Topics...); err != nil {
		logger.Warn("could not create topics yet; the consumer and relay will retry", slog.Any("error", err))
	}
	cancel()

	logger.Info("payment-worker started", slog.Duration("reconcile_interval", cfg.Interval),
		slog.Any("brokers", cfg.Kafka.Brokers), slog.String("admin", cfg.AdminAddr))
	worker.Run(ctx) // returns once every job has stopped (in-flight work finishes first)
	logger.Info("payment-worker stopped")
	return nil
}
