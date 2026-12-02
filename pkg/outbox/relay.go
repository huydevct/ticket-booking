package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"

	"go.opentelemetry.io/otel/trace"

	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/tracing"
)

// Producer publishes records synchronously (*kgo.Client implements it).
type Producer interface {
	ProduceSync(ctx context.Context, rs ...*kgo.Record) kgo.ProduceResults
}

// RelayConfig configures a Relay.
type RelayConfig struct {
	Pool     *pgxpool.Pool
	Producer Producer
	// LockID is the PostgreSQL advisory lock that makes one relay active at a time (per database).
	LockID    int64
	BatchSize int // default 100
	// PollInterval is the safety net: the relay normally wakes up on the NOTIFY sent by Enqueue,
	// and polls only in case a notification was missed (listener reconnecting). Default 1s.
	PollInterval time.Duration
	// Retention: published rows older than this are deleted. Default 72h. Keeping them a while
	// helps debugging ("was it published, when?").
	Retention time.Duration
	Logger    *slog.Logger
	Metrics   *RelayMetrics // optional
}

// Relay publishes outbox rows to Kafka, in insertion order, at least once.
//
// One batch = one transaction: take the advisory lock, read the oldest unpublished rows, publish
// them and wait for the acks, mark them published, commit. A crash between publishing and the
// commit publishes the batch again (consumers deduplicate on the message ID); nothing is lost.
//
// Only one relay publishes at a time (pg_try_advisory_xact_lock). Several relays working in
// parallel would publish the messages of one order out of order.
type Relay struct {
	cfg         RelayConfig
	lastCleanup time.Time
}

// NewRelay builds a Relay.
func NewRelay(cfg RelayConfig) (*Relay, error) {
	if cfg.Pool == nil || cfg.Producer == nil {
		return nil, errors.New("outbox relay: pool and producer are required")
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = time.Second
	}
	if cfg.Retention <= 0 {
		cfg.Retention = 72 * time.Hour
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Relay{cfg: cfg}, nil
}

// Run publishes until ctx is cancelled. It runs a batch as soon as a transaction that enqueued
// messages commits (LISTEN), and at least every PollInterval.
func (r *Relay) Run(ctx context.Context) error {
	r.cfg.Logger.InfoContext(ctx, "outbox relay started")
	wake := make(chan struct{}, 1)
	listenCtx, stopListening := context.WithCancel(ctx)
	var listener sync.WaitGroup
	listener.Go(func() { r.listen(listenCtx, wake) })
	defer func() { stopListening(); listener.Wait() }()

	backoff := r.cfg.PollInterval
	for {
		n, err := r.PublishBatch(ctx)
		if ctx.Err() != nil {
			r.cfg.Logger.InfoContext(ctx, "outbox relay stopped")
			return nil //nolint:nilerr // shutting down: a batch interrupted by cancellation is not an error
		}
		wait := r.cfg.PollInterval
		switch {
		case err != nil:
			r.cfg.Logger.ErrorContext(ctx, "outbox relay: publish failed; rows stay in the outbox", slog.Any("error", err))
			backoff = min(backoff*2, 10*time.Second)
			wait = backoff
		case n == r.cfg.BatchSize:
			wait = 0 // more waiting: keep going
			backoff = r.cfg.PollInterval
		default:
			backoff = r.cfg.PollInterval
		}
		if time.Since(r.lastCleanup) > time.Hour {
			r.cleanup(ctx)
		}
		r.updateLag(ctx)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				r.cfg.Logger.InfoContext(ctx, "outbox relay stopped")
				return nil
			case <-wake:
				if err != nil { // Kafka is failing: a notification must not cut the back-off short
					<-timer.C
				}
				timer.Stop()
			case <-timer.C:
			}
		}
	}
}

// listen keeps a dedicated connection LISTENing on NotifyChannel and signals wake for every
// notification. If the connection breaks, it reconnects after a second; meanwhile the relay
// still polls, so nothing is lost — only delayed by up to PollInterval.
func (r *Relay) listen(ctx context.Context, wake chan<- struct{}) {
	for {
		err := r.waitForNotifications(ctx, wake)
		if ctx.Err() != nil {
			return
		}
		r.cfg.Logger.WarnContext(ctx, "outbox relay: LISTEN connection lost; polling until it is back", slog.Any("error", err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (r *Relay) waitForNotifications(ctx context.Context, wake chan<- struct{}) error {
	pc, err := r.cfg.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	// Take the connection out of the pool for good: a LISTENing session must not be handed to
	// other callers, and it is closed (not returned) when we stop.
	conn := pc.Hijack()
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, "LISTEN "+NotifyChannel); err != nil {
		return err
	}
	signal(wake) // rows committed before LISTEN took effect
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}
		signal(wake)
	}
}

// signal wakes the relay without blocking: one pending wake-up is enough, since a batch publishes
// everything committed so far.
func signal(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

type row struct {
	id        int64
	messageID string
	topic     string
	key       string
	typ       string
	payload   []byte
	headers   []byte
	createdAt time.Time
}

// publishSpan continues the trace stored with the message (the request that wrote it) with a
// producer span that starts when the row was written and ends when Kafka has it: its length is the
// time the message waited in the outbox. The consumer's span becomes its child.
// It returns nil for messages written without a trace.
func publishSpan(ctx context.Context, x row, headers map[string]string) trace.Span {
	ctx = tracing.Extract(ctx, headers)
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return nil
	}
	start := x.createdAt
	if now := time.Now(); start.After(now) { // clock skew between the writer and the relay
		start = now
	}
	ctx, span := tracing.Tracer("outbox").Start(ctx, "publish "+x.typ,
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithTimestamp(start),
		trace.WithAttributes(
			tracing.String("messaging.system", "kafka"),
			tracing.String("messaging.destination.name", x.topic),
			tracing.String("messaging.message.id", x.messageID),
			tracing.String("messaging.kafka.message.key", x.key),
		))
	tracing.Inject(ctx, headers)
	return span
}

// PublishBatch publishes up to BatchSize rows and returns how many it published.
// It returns 0 without error when another relay holds the lock.
func (r *Relay) PublishBatch(ctx context.Context) (int, error) {
	published := 0
	err := pgx.BeginFunc(ctx, r.cfg.Pool, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, r.cfg.LockID).Scan(&locked); err != nil {
			return fmt.Errorf("advisory lock: %w", err)
		}
		if !locked {
			return nil
		}
		rows, err := tx.Query(ctx, `
			SELECT id, message_id::text, topic, key, type, payload, headers, created_at
			FROM outbox_messages WHERE published_at IS NULL ORDER BY id LIMIT $1`, r.cfg.BatchSize)
		if err != nil {
			return fmt.Errorf("read outbox: %w", err)
		}
		batch, err := pgx.CollectRows(rows, func(cr pgx.CollectableRow) (row, error) {
			var x row
			err := cr.Scan(&x.id, &x.messageID, &x.topic, &x.key, &x.typ, &x.payload, &x.headers, &x.createdAt)
			return x, err
		})
		if err != nil {
			return fmt.Errorf("read outbox: %w", err)
		}
		if len(batch) == 0 {
			return nil
		}

		records := make([]*kgo.Record, len(batch))
		ids := make([]int64, len(batch))
		spans := make([]trace.Span, 0, len(batch))
		defer func() {
			for _, sp := range spans {
				sp.End()
			}
		}()
		for i, x := range batch {
			headers := map[string]string{}
			if err := json.Unmarshal(x.headers, &headers); err != nil {
				return fmt.Errorf("outbox row %d: headers: %w", x.id, err)
			}
			if sp := publishSpan(ctx, x, headers); sp != nil {
				spans = append(spans, sp)
			}
			msg := kafkax.Message{
				ID: x.messageID, Type: x.typ, Source: headers[kafkax.HeaderSource], Time: x.createdAt,
				Topic: x.topic, Key: x.key, ContentType: headers[kafkax.HeaderContentType], Payload: x.payload, Headers: headers,
			}
			records[i] = msg.Record()
			ids[i] = x.id
		}
		// The records of one key go to one partition; the idempotent producer keeps their order.
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := r.cfg.Producer.ProduceSync(pctx, records...).FirstErr(); err != nil {
			for _, sp := range spans {
				tracing.Fail(sp, err)
			}
			return fmt.Errorf("publish %d messages: %w", len(records), err)
		}
		if _, err := tx.Exec(ctx, `UPDATE outbox_messages SET published_at = now() WHERE id = ANY ($1)`, ids); err != nil {
			return fmt.Errorf("mark published: %w", err)
		}
		published = len(batch)
		return nil
	})
	if err != nil {
		return 0, err
	}
	r.cfg.Metrics.published(published)
	return published, nil
}

func (r *Relay) cleanup(ctx context.Context) {
	r.lastCleanup = time.Now()
	tag, err := r.cfg.Pool.Exec(ctx, `DELETE FROM outbox_messages WHERE published_at < now() - $1::interval`,
		fmt.Sprintf("%d seconds", int64(r.cfg.Retention.Seconds())))
	if err != nil {
		r.cfg.Logger.WarnContext(ctx, "outbox cleanup failed", slog.Any("error", err))
		return
	}
	if n := tag.RowsAffected(); n > 0 {
		r.cfg.Logger.InfoContext(ctx, "outbox cleanup", slog.Int64("deleted", n))
	}
}

func (r *Relay) updateLag(ctx context.Context) {
	if r.cfg.Metrics == nil {
		return
	}
	var pending int64
	var age float64
	err := r.cfg.Pool.QueryRow(ctx, `
		SELECT count(*), COALESCE(EXTRACT(EPOCH FROM now() - min(created_at)), 0)::float8
		FROM outbox_messages WHERE published_at IS NULL`).Scan(&pending, &age)
	if err != nil {
		return
	}
	r.cfg.Metrics.pending.Set(float64(pending))
	r.cfg.Metrics.oldestAge.Set(age)
}

// RelayMetrics are the relay metrics.
type RelayMetrics struct {
	publishedTotal prometheus.Counter
	pending        prometheus.Gauge
	oldestAge      prometheus.Gauge
}

// NewRelayMetrics registers the relay metrics on reg.
func NewRelayMetrics(reg prometheus.Registerer) *RelayMetrics {
	m := &RelayMetrics{
		publishedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "outbox_published_total", Help: "Outbox messages published to Kafka.",
		}),
		pending: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "outbox_pending_messages", Help: "Outbox messages not published yet.",
		}),
		oldestAge: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "outbox_oldest_pending_age_seconds", Help: "Age of the oldest unpublished outbox message (relay lag).",
		}),
	}
	reg.MustRegister(m.publishedTotal, m.pending, m.oldestAge)
	return m
}

func (m *RelayMetrics) published(n int) {
	if m != nil && n > 0 {
		m.publishedTotal.Add(float64(n))
	}
}
