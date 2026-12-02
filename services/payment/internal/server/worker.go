package server

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/outbox"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/messaging"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/config"
)

// outboxLockID is the advisory lock of payment's outbox relay (any constant unique per database).
const outboxLockID = 0x7061796d656e74 // "payment"

// WorkerDeps are the runtime dependencies of the payment worker.
type WorkerDeps struct {
	Config   config.Worker
	Pool     *pgxpool.Pool
	Bank     app.Bank
	Producer outbox.Producer
	Clock    app.Clock
	Logger   *slog.Logger
	Registry prometheus.Registerer
}

// Worker runs the background jobs of payment:
//   - consume booking's commands (ChargeRequested, RefundRequested)
//   - relay the outbox (payment events) to Kafka
//   - reconcile with the bank every RECONCILE_INTERVAL
type Worker struct {
	cfg        config.Worker
	logger     *slog.Logger
	Service    *app.Service
	Reconciler *app.Reconciler
	Relay      *outbox.Relay
	Consumer   *kafkax.Consumer
	findings   *prometheus.CounterVec
	runs       *prometheus.CounterVec
}

// NewWorker assembles the worker.
func NewWorker(d WorkerDeps) (*Worker, error) {
	svc := NewService(d.Pool, d.Bank, d.Clock, d.Logger, d.Config.MaxCallDuration)
	relay, err := outbox.NewRelay(outbox.RelayConfig{
		Pool: d.Pool, Producer: d.Producer, LockID: outboxLockID,
		BatchSize: d.Config.Outbox.BatchSize, PollInterval: d.Config.Outbox.PollInterval,
		Logger: d.Logger.With(slog.String("component", "outbox-relay")), Metrics: outbox.NewRelayMetrics(d.Registry),
	})
	if err != nil {
		return nil, err
	}
	consumer, err := kafkax.NewConsumer(kafkax.ConsumerConfig{
		Kafka: KafkaConfig(d.Config.Kafka), Group: messaging.CommandsConsumerGroup, Topic: messaging.TopicPaymentCommands,
		MaxAttempts: d.Config.Kafka.ConsumerMaxAttempts, RetryDelay: d.Config.Kafka.ConsumerRetryDelay,
		// A command may wait for the bank (retries + backoff) for up to MaxCallDuration.
		HandlerTimeout: d.Config.MaxCallDuration + 10*time.Second,
		Logger:         d.Logger.With(slog.String("component", "commands-consumer")), Metrics: kafkax.NewMetrics(d.Registry),
	}, messaging.CommandsHandler(svc, d.Logger))
	if err != nil {
		return nil, err
	}
	w := &Worker{
		cfg: d.Config, logger: d.Logger, Service: svc, Relay: relay, Consumer: consumer,
		Reconciler: app.NewReconciler(svc, app.ReconcilerConfig{
			PendingGrace: d.Config.PendingGrace, AbandonAfter: d.Config.AbandonAfter,
			Window: d.Config.Window, BatchSize: d.Config.BatchSize,
		}, d.Logger),
		findings: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "reconciliation_findings_total",
			Help: "Findings of the reconciliation job, by kind.",
		}, []string{"kind"}),
		runs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "reconciliation_runs_total",
			Help: "Reconciliation runs, by result.",
		}, []string{"result"}),
	}
	d.Registry.MustRegister(w.findings, w.runs)
	return w, nil
}

// KafkaConfig converts the Kafka configuration.
func KafkaConfig(c config.Kafka) kafkax.Config {
	return kafkax.Config{Brokers: c.Brokers, ClientID: "payment", Partitions: c.Partitions, ReplicationFactor: 1}
}

// Topics are the topics payment uses; they are created at start-up if missing.
var Topics = []string{messaging.TopicPaymentCommands, messaging.TopicPaymentEvents}

// Run runs every job until ctx is cancelled. The jobs are independent (reconciliation keeps
// working while Kafka is down); a job that fails is restarted after a pause.
func (w *Worker) Run(ctx context.Context) {
	jobs := map[string]func(context.Context) error{
		"reconcile":         w.reconcileLoop,
		"outbox-relay":      w.Relay.Run,
		"commands-consumer": w.Consumer.Run,
	}
	var wg sync.WaitGroup
	for name, job := range jobs {
		wg.Go(func() {
			for {
				err := job(ctx)
				if ctx.Err() != nil || err == nil {
					return
				}
				w.logger.ErrorContext(ctx, "worker job failed; restarting", slog.String("job", name), slog.Any("error", err))
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
		})
	}
	wg.Wait()
}

func (w *Worker) reconcileLoop(ctx context.Context) error {
	ticker := time.NewTicker(w.cfg.Interval)
	defer ticker.Stop()
	for {
		w.ReconcileOnce(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// ReconcileOnce runs one reconciliation pass and records its metrics. A pass is not interrupted
// by shutdown: each step is idempotent, but finishing keeps the logs and metrics consistent.
func (w *Worker) ReconcileOnce(ctx context.Context) {
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.cfg.Interval+time.Minute)
	defer cancel()
	rep, err := w.Reconciler.Run(runCtx)
	for kind, n := range rep.Counts {
		w.findings.WithLabelValues(kind).Add(float64(n))
	}
	switch {
	case err != nil:
		w.runs.WithLabelValues("error").Inc()
		w.logger.ErrorContext(ctx, "reconciliation failed", slog.Any("error", err))
	case rep.NeedsAttention():
		w.runs.WithLabelValues("needs_attention").Inc()
		w.logger.ErrorContext(ctx, "reconciliation found problems", slog.Any("counts", rep.Counts))
	default:
		w.runs.WithLabelValues("ok").Inc()
		w.logger.InfoContext(ctx, "reconciliation done", slog.Any("counts", rep.Counts))
	}
}
