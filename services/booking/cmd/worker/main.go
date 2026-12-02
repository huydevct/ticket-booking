// Command worker runs the background jobs of the booking service:
//   - expire pending orders whose hold time has passed (FOR UPDATE SKIP LOCKED: replicas share the work)
//   - relay the transactional outbox to Kafka (one active relay at a time: advisory lock)
//   - consume payment events into the checkout saga (consumer group: partitions are shared)
//   - act on saga steps that timed out (ask payment, re-send the command, or compensate)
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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/svcauth"
	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/paymentgrpc"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/config"
	"github.com/huydevct/ticket-booking/services/booking/internal/server"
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
	shutdownTracing := tracing.Setup("booking-worker")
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

	var payments app.PaymentStatusReader
	if cfg.Payment.Addr != "" {
		signer, err := svcauth.NewSigner(svcauth.SignerConfig{
			Secret: []byte(cfg.Payment.InternalAuthSecret), Service: "booking", Audience: "payment", TTL: 5 * time.Minute,
		})
		if err != nil {
			return err
		}
		conn, err := paymentgrpc.Dial(cfg.Payment.Addr, signer) // lazy: payment may be down now
		if err != nil {
			return err
		}
		defer conn.Close()
		payments = paymentgrpc.New(conn)
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	worker, err := server.NewWorker(server.WorkerDeps{
		Config: cfg, Pool: pool, Producer: producer, Payments: payments,
		Clock: clock.System{}, Logger: logger, Registry: reg,
	})
	if err != nil {
		return err
	}

	admin := &http.Server{Addr: cfg.AdminAddr, Handler: adminHandler(reg, func(ctx context.Context) error {
		if err := pool.Ping(ctx); err != nil {
			return err
		}
		return kafkax.Ping(ctx, producer)
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := admin.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			logger.Error("admin server stopped", slog.Any("error", err))
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = admin.Shutdown(shutdownCtx)
	}()

	ensureCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	if err := server.EnsureTopics(ensureCtx, cfg.Kafka); err != nil {
		logger.Warn("could not create topics yet; the relay will retry", slog.Any("error", err))
	}
	cancel()

	logger.Info("booking-worker started", slog.Duration("interval", cfg.Interval), slog.Any("brokers", cfg.Kafka.Brokers),
		slog.Duration("saga_step_timeout", cfg.Saga.StepTimeout), slog.Bool("payment_query", payments != nil),
		slog.String("admin", cfg.AdminAddr))
	worker.Run(ctx) // returns once every job has stopped (in-flight work finishes first)
	logger.Info("booking-worker stopped")
	return nil
}

// adminHandler serves /metrics, /healthz and /readyz (database and Kafka reachable).
func adminHandler(reg *prometheus.Registry, ready func(context.Context) error) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := ready(ctx); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}
