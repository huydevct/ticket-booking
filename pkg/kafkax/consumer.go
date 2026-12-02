package kafkax

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/tracing"
)

// Handler processes one message. It must be idempotent: delivery is at-least-once.
//
// Returning nil commits the message. Returning an error forwards it to the retry topic, or to the
// dead-letter topic when the error is Permanent or the attempts are used up.
type Handler func(ctx context.Context, m Message) error

type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Permanent marks an error that retrying cannot fix (malformed message, unknown type, invalid
// data). The message goes straight to the dead-letter topic.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

// IsPermanent reports whether err was marked with Permanent.
func IsPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

// ConsumerConfig configures a Consumer.
type ConsumerConfig struct {
	Kafka Config
	Group string
	Topic string
	// RetryTopic and DLQTopic default to "<topic>.<group>.retry" and "<topic>.<group>.dlq":
	// they belong to one consumer group, not to the topic (another group may succeed where we fail).
	RetryTopic string
	DLQTopic   string
	// MaxAttempts is the total number of deliveries (first + retries) before dead-lettering. Default 5.
	MaxAttempts int
	// RetryDelay is how long a failed message waits in the retry topic. Default 5s.
	// It is a constant on purpose: delivery times in the retry topic then grow with the offsets, so
	// the retry consumer only ever waits for the head of the partition.
	RetryDelay time.Duration
	// HandlerTimeout bounds one handler call. Default 30s.
	HandlerTimeout time.Duration
	Logger         *slog.Logger
	Metrics        *Metrics // optional
}

func (c *ConsumerConfig) setDefaults() {
	if c.RetryTopic == "" {
		c.RetryTopic = c.Topic + "." + c.Group + ".retry"
	}
	if c.DLQTopic == "" {
		c.DLQTopic = c.Topic + "." + c.Group + ".dlq"
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 5
	}
	if c.RetryDelay <= 0 {
		c.RetryDelay = 5 * time.Second
	}
	if c.HandlerTimeout <= 0 {
		c.HandlerTimeout = 30 * time.Second
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
}

// Consumer consumes one topic with a consumer group, at least once.
//
//	topic ──▶ handler ──ok──▶ commit
//	              └─error──▶ <topic>.<group>.retry ──(after RetryDelay)──▶ handler ──▶ ... ──▶ <topic>.<group>.dlq
//
// Records of one partition are handled one at a time, in order; partitions are handled in
// parallel. Offsets are committed only after every polled record was handled or forwarded,
// so a crash re-delivers instead of losing messages.
type Consumer struct {
	cfg     ConsumerConfig
	handler Handler
}

// NewConsumer builds a Consumer.
func NewConsumer(cfg ConsumerConfig, h Handler) (*Consumer, error) {
	if cfg.Group == "" || cfg.Topic == "" || len(cfg.Kafka.Brokers) == 0 {
		return nil, errors.New("kafka consumer: brokers, group and topic are required")
	}
	if h == nil {
		return nil, errors.New("kafka consumer: a handler is required")
	}
	cfg.setDefaults()
	return &Consumer{cfg: cfg, handler: h}, nil
}

// Topics returns every topic the consumer reads or writes.
func (c *Consumer) Topics() []string { return []string{c.cfg.Topic, c.cfg.RetryTopic, c.cfg.DLQTopic} }

// Run consumes until ctx is cancelled. The topics are created first if needed.
func (c *Consumer) Run(ctx context.Context) error {
	if err := EnsureTopics(ctx, c.cfg.Kafka, c.Topics()...); err != nil {
		return err
	}
	stages := []struct {
		group, topic string
		retry        bool
	}{
		{c.cfg.Group, c.cfg.Topic, false},
		{c.cfg.Group + ".retry", c.cfg.RetryTopic, true},
	}
	var wg sync.WaitGroup
	errs := make([]error, len(stages))
	for i, st := range stages {
		wg.Go(func() { errs[i] = c.loop(ctx, st.group, st.topic, st.retry) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (c *Consumer) loop(ctx context.Context, group, topic string, retry bool) error {
	opts := append(c.cfg.Kafka.baseOpts(),
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		// A new group starts from the beginning: commands produced before the first deployment of
		// the consumer must not be skipped.
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
		// No rebalance while we handle a polled batch: we commit exactly what we handled.
		kgo.BlockRebalanceOnPoll(),
		kgo.FetchMaxWait(500*time.Millisecond),
		// How long the group waits for a member that stopped heartbeating (crashed, SIGKILL)
		// before giving its partitions to another member. Kafka's default (45s) tolerates long
		// GC pauses; our handlers are small Go services, so we prefer a faster failover. Members
		// that leave cleanly (SIGTERM) hand their partitions over immediately anyway.
		kgo.SessionTimeout(10*time.Second),
		// Forwarding to the retry/dead-letter topics uses this same client.
		kgo.RequiredAcks(kgo.AllISRAcks()),
	)
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return fmt.Errorf("kafka consumer %s: %w", group, err)
	}
	// With BlockRebalanceOnPoll, leaving the group on Close waits for AllowRebalance.
	defer func() { cl.AllowRebalance(); cl.Close() }()
	log := c.cfg.Logger.With(slog.String("group", group), slog.String("topic", topic))
	log.InfoContext(ctx, "kafka consumer started")

	for {
		fetches := cl.PollRecords(ctx, 100)
		if ctx.Err() != nil || fetches.IsClientClosed() {
			log.InfoContext(ctx, "kafka consumer stopped")
			return nil
		}
		for _, fe := range fetches.Errors() {
			log.WarnContext(ctx, "kafka fetch error", slog.Int("partition", int(fe.Partition)), slog.Any("error", fe.Err))
		}

		var wg sync.WaitGroup
		var mu sync.Mutex
		complete := true
		fetches.EachPartition(func(p kgo.FetchTopicPartition) {
			wg.Go(func() {
				for _, r := range p.Records {
					if !c.process(ctx, cl, r, retry) {
						mu.Lock()
						complete = false
						mu.Unlock()
						return
					}
				}
			})
		})
		wg.Wait()

		if !complete {
			// Shutting down in the middle of a batch: do not commit; the rest is re-delivered.
			cl.AllowRebalance()
			log.InfoContext(ctx, "kafka consumer stopped before finishing a batch; it will be re-delivered")
			return nil
		}
		// Commit even if we are shutting down: the whole batch was handled.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := cl.CommitUncommittedOffsets(cctx); err != nil {
			// Not fatal: the batch will be re-delivered and handled again (handlers are idempotent).
			log.WarnContext(ctx, "kafka commit failed", slog.Any("error", err))
		}
		cancel()
		cl.AllowRebalance()
	}
}

// process handles one record, or forwards it to the retry or dead-letter topic.
// It returns false only when ctx was cancelled before the record was dealt with.
func (c *Consumer) process(ctx context.Context, cl *kgo.Client, r *kgo.Record, retry bool) bool {
	if ctx.Err() != nil {
		return false // shutting down: leave the rest of the batch for the next owner
	}
	m := FromRecord(r)
	if retry && !sleepUntil(ctx, m.NotBefore()) {
		return false
	}
	attempt := m.Attempt()
	err := c.handle(ctx, m, attempt)
	if err == nil {
		c.cfg.Metrics.count(c.cfg.Topic, "ok")
		return true
	}

	fwd, outcome := c.forward(m, attempt, err)
	logAttrs := []any{
		slog.String("topic", m.Topic), slog.String("message_id", m.ID), slog.String("type", m.Type),
		slog.String("key", m.Key), slog.Int("attempt", attempt), slog.Any("error", err), slog.String("to", fwd.Topic),
	}
	if outcome == "dead_lettered" {
		c.cfg.Logger.ErrorContext(ctx, "message dead-lettered", logAttrs...)
	} else {
		c.cfg.Logger.WarnContext(ctx, "message failed; will retry", logAttrs...)
	}
	// The message must not be lost: keep trying to forward it until it is written or we stop.
	for {
		err := cl.ProduceSync(ctx, fwd).FirstErr()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return false
		}
		c.cfg.Logger.ErrorContext(ctx, "forward failed message", slog.String("to", fwd.Topic), slog.Any("error", err))
		if !sleepUntil(ctx, time.Now().Add(time.Second)) {
			return false
		}
	}
	c.cfg.Metrics.count(c.cfg.Topic, outcome)
	return true
}

// handle runs the handler with its own timeout, the producer's trace context and request ID,
// and turns a panic into an error.
func (c *Consumer) handle(ctx context.Context, m Message, attempt int) (err error) {
	// Let an in-flight message finish on shutdown instead of failing it half-way.
	hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.HandlerTimeout)
	defer cancel()
	hctx = tracing.Extract(hctx, m.Headers)
	if id := m.Headers[HeaderRequestID]; id != "" {
		hctx = logx.WithRequestID(hctx, id)
	}
	hctx, span := tracing.Tracer("kafkax").Start(hctx, "consume "+m.Type, trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			tracing.String("messaging.system", "kafka"),
			tracing.String("messaging.destination.name", m.Topic),
			tracing.String("messaging.consumer.group.name", c.cfg.Group),
			tracing.String("messaging.message.id", m.ID),
			tracing.String("messaging.kafka.message.key", m.Key),
		))
	start := time.Now()
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("handler panic: %v", rec)
			c.cfg.Logger.ErrorContext(hctx, "kafka handler panic", slog.Any("panic", rec), slog.String("message_id", m.ID))
		}
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
		c.cfg.Metrics.observe(hctx, c.cfg.Topic, time.Since(start))
	}()
	c.cfg.Logger.DebugContext(hctx, "handling message", slog.String("type", m.Type), slog.String("key", m.Key),
		slog.String("message_id", m.ID), slog.Int("attempt", attempt))
	return c.handler(hctx, m)
}

// forward builds the record that sends a failed message to the retry or dead-letter topic.
func (c *Consumer) forward(m Message, attempt int, err error) (*kgo.Record, string) {
	out := m
	out.Headers = make(map[string]string, len(m.Headers)+6)
	for k, v := range m.Headers {
		out.Headers[k] = v
	}
	if out.Headers[HeaderOriginalTopic] == "" {
		out.Headers[HeaderOriginalTopic] = m.Topic
		out.Headers[HeaderOriginalPartition] = strconv.Itoa(int(m.Partition))
		out.Headers[HeaderOriginalOffset] = strconv.FormatInt(m.Offset, 10)
	}
	msg := err.Error()
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	out.Headers[HeaderError] = msg

	if IsPermanent(err) || attempt >= c.cfg.MaxAttempts {
		out.Topic = c.cfg.DLQTopic
		out.Headers[HeaderAttempt] = strconv.Itoa(attempt)
		delete(out.Headers, HeaderNotBefore)
		return out.Record(), "dead_lettered"
	}
	out.Topic = c.cfg.RetryTopic
	out.Headers[HeaderAttempt] = strconv.Itoa(attempt + 1)
	out.Headers[HeaderNotBefore] = time.Now().Add(c.cfg.RetryDelay).UTC().Format(time.RFC3339Nano)
	return out.Record(), "retried"
}

// sleepUntil waits until t; it returns false if ctx ends first.
func sleepUntil(ctx context.Context, t time.Time) bool {
	d := time.Until(t)
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Metrics are the consumer metrics, shared by every consumer of a process.
type Metrics struct {
	messages *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

// NewMetrics registers the consumer metrics on reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		messages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kafka_consumer_messages_total",
			Help: "Consumed messages by topic and outcome (ok, retried, dead_lettered).",
		}, []string{"topic", "outcome"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "kafka_consumer_handle_seconds",
			Help:    "Time spent in the message handler.",
			Buckets: prometheus.DefBuckets,
		}, []string{"topic"}),
	}
	reg.MustRegister(m.messages, m.duration)
	return m
}

func (m *Metrics) count(topic, outcome string) {
	if m != nil {
		m.messages.WithLabelValues(topic, outcome).Inc()
	}
}

func (m *Metrics) observe(ctx context.Context, topic string, d time.Duration) {
	if m != nil {
		tracing.Observe(ctx, m.duration.WithLabelValues(topic), d.Seconds())
	}
}
