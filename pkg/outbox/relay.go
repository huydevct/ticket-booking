package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/huydevct/ticket-booking/pkg/kafkax"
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
	LockID       int64
	BatchSize    int           // default 100
	PollInterval time.Duration // pause when the outbox is empty; default 200ms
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
		cfg.PollInterval = 200 * time.Millisecond
	}
	if cfg.Retention <= 0 {
		cfg.Retention = 72 * time.Hour
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Relay{cfg: cfg}, nil
}

// Run publishes until ctx is cancelled.
func (r *Relay) Run(ctx context.Context) error {
	r.cfg.Logger.InfoContext(ctx, "outbox relay started")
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
			select {
			case <-ctx.Done():
				r.cfg.Logger.InfoContext(ctx, "outbox relay stopped")
				return nil
			case <-time.After(wait):
			}
		}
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
		for i, x := range batch {
			headers := map[string]string{}
			if err := json.Unmarshal(x.headers, &headers); err != nil {
				return fmt.Errorf("outbox row %d: headers: %w", x.id, err)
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
