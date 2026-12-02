package server

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/outbox"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/messaging"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/config"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// outboxLockID is the advisory lock of booking's outbox relay (any constant unique per database).
const outboxLockID = 0x626f6f6b696e67 // "booking"

// WorkerDeps are the runtime dependencies of the background worker.
type WorkerDeps struct {
	Config   config.Worker
	Pool     *pgxpool.Pool
	Producer outbox.Producer         // Kafka producer of the outbox relay
	Payments app.PaymentStatusReader // optional: lets timed-out saga steps ask payment directly
	Clock    clock.Clock
	Logger   *slog.Logger
	Registry prometheus.Registerer
}

// Worker runs the background jobs of booking:
//   - expire pending orders whose hold ran out
//   - relay the outbox to Kafka
//   - consume payment events into the checkout saga
//   - act on saga steps that timed out
type Worker struct {
	cfg      config.Worker
	logger   *slog.Logger
	Expirer  *app.OrderExpirer
	Saga     *app.SagaService
	Relay    *outbox.Relay
	Consumer *kafkax.Consumer
}

// NewWorker assembles the worker.
func NewWorker(d WorkerDeps) (*Worker, error) {
	store := postgres.NewStore(d.Pool, d.Clock.Now)
	saga, err := app.NewSagaService(store.Repos(), store, d.Payments, d.Clock, d.Logger, SagaConfig(d.Config.Saga),
		newSagaMetrics(d.Registry))
	if err != nil {
		return nil, err
	}
	relay, err := outbox.NewRelay(outbox.RelayConfig{
		Pool: d.Pool, Producer: d.Producer, LockID: outboxLockID,
		BatchSize: d.Config.Outbox.BatchSize, PollInterval: d.Config.Outbox.PollInterval,
		Logger: d.Logger.With(slog.String("component", "outbox-relay")), Metrics: outbox.NewRelayMetrics(d.Registry),
	})
	if err != nil {
		return nil, err
	}
	consumer, err := kafkax.NewConsumer(kafkax.ConsumerConfig{
		Kafka: KafkaConfig(d.Config.Kafka), Group: messaging.SagaConsumerGroup, Topic: messaging.TopicPaymentEvents,
		MaxAttempts: d.Config.Kafka.ConsumerMaxAttempts, RetryDelay: d.Config.Kafka.ConsumerRetryDelay,
		Logger: d.Logger.With(slog.String("component", "saga-consumer")), Metrics: kafkax.NewMetrics(d.Registry),
	}, messaging.PaymentEventsHandler(saga, d.Logger))
	if err != nil {
		return nil, err
	}
	return &Worker{
		cfg: d.Config, logger: d.Logger, Expirer: app.NewOrderExpirer(store, d.Clock),
		Saga: saga, Relay: relay, Consumer: consumer,
	}, nil
}

// KafkaConfig converts the Kafka configuration.
func KafkaConfig(c config.Kafka) kafkax.Config {
	return kafkax.Config{Brokers: c.Brokers, ClientID: "booking", Partitions: c.Partitions, ReplicationFactor: 1}
}

// Topics are the topics booking produces to; they are created at start-up if missing.
var Topics = []string{messaging.TopicPaymentCommands, messaging.TopicPaymentEvents, messaging.TopicSeatEvents}

// Run runs every job until ctx is cancelled. The jobs are independent: one failing (e.g. Kafka
// down) does not stop the others — expiring holds keeps working without Kafka. A failed job is
// restarted after a pause.
func (w *Worker) Run(ctx context.Context) {
	jobs := map[string]func(context.Context) error{
		"expire-orders": func(ctx context.Context) error {
			return w.every(ctx, w.cfg.Interval, func(ctx context.Context) { w.expireRound(ctx) })
		},
		"saga-timeouts": func(ctx context.Context) error {
			// Check often: a deadline should not wait a whole step for the check to notice it.
			interval := min(w.cfg.Interval, max(w.cfg.Saga.StepTimeout/5, 100*time.Millisecond))
			return w.every(ctx, interval, func(ctx context.Context) { w.timeoutRound(ctx) })
		},
		"outbox-relay":  w.Relay.Run,
		"saga-consumer": w.Consumer.Run,
	}
	var wg sync.WaitGroup
	for name, job := range jobs {
		wg.Go(func() {
			// Retry a job that fails at start (e.g. Kafka not reachable yet) instead of giving up.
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

// every runs fn every interval until ctx is cancelled. A round always finishes once started.
func (w *Worker) every(ctx context.Context, interval time.Duration, fn func(context.Context)) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		fn(context.WithoutCancel(ctx))
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// expireRound drains every due order, one batch (= one transaction) at a time.
func (w *Worker) expireRound(ctx context.Context) {
	total := 0
	for {
		n, err := w.Expirer.ExpireDue(ctx, w.cfg.BatchSize)
		if err != nil {
			w.logger.ErrorContext(ctx, "expire orders", slog.Any("error", err))
			return
		}
		total += n
		if n < w.cfg.BatchSize {
			break
		}
	}
	if total > 0 {
		w.logger.InfoContext(ctx, "expired orders", slog.Int("count", total))
	}
}

func (w *Worker) timeoutRound(ctx context.Context) {
	for {
		n, err := w.Saga.HandleTimeouts(ctx, w.cfg.BatchSize)
		if err != nil {
			w.logger.ErrorContext(ctx, "saga timeouts", slog.Any("error", err))
			return
		}
		if n < w.cfg.BatchSize {
			return
		}
	}
}

// sagaMetrics counts saga transitions.
type sagaMetrics struct{ transitions *prometheus.CounterVec }

func newSagaMetrics(reg prometheus.Registerer) *sagaMetrics {
	m := &sagaMetrics{transitions: prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "checkout_saga_transitions_total",
		Help: "Checkout saga state changes.",
	}, []string{"from", "to"})}
	reg.MustRegister(m.transitions)
	return m
}

func (m *sagaMetrics) SagaTransition(from, to domain.SagaState) {
	m.transitions.WithLabelValues(string(from), string(to)).Inc()
}

// EnsureTopics creates booking's topics.
func EnsureTopics(ctx context.Context, c config.Kafka) error {
	if err := kafkax.EnsureTopics(ctx, KafkaConfig(c), Topics...); err != nil {
		return fmt.Errorf("ensure topics: %w", err)
	}
	return nil
}
