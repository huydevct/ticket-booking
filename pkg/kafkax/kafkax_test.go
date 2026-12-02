package kafkax_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/testkit/redpandatest"
	"github.com/huydevct/ticket-booking/pkg/tracing"
)

var cluster *redpandatest.Cluster

func TestMain(m *testing.M) {
	flag.Parse()
	_, _ = tracing.Setup(context.Background(), "kafkax-test")
	if testing.Short() {
		os.Exit(m.Run()) // only the tests that need no Docker run (they check testing.Short)
	}
	var err error
	if cluster, err = redpandatest.Start(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	cluster.Close()
	os.Exit(code)
}

// testLogger shows consumer logs with -v only.
func testLogger() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.DiscardHandler)
}

func needKafka(t *testing.T) {
	t.Helper()
	if cluster == nil {
		t.Skip("needs Docker (Redpanda); skipped in -short mode")
	}
}

func TestMessageRecordRoundTrip(t *testing.T) {
	at := time.Date(2030, 1, 2, 3, 4, 5, 6, time.UTC)
	in := kafkax.Message{
		ID: "m1", Type: "payment.v1.ChargeRequested", Source: "booking", Time: at, Topic: "t", Key: "order-1",
		ContentType: kafkax.ContentTypeJSON, Payload: []byte(`{"a":1}`),
		Headers: map[string]string{"traceparent": "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", kafkax.HeaderAttempt: "3"},
	}
	out := kafkax.FromRecord(in.Record())
	if out.ID != in.ID || out.Type != in.Type || out.Source != in.Source || !out.Time.Equal(at) || out.Key != in.Key ||
		out.ContentType != in.ContentType || string(out.Payload) != string(in.Payload) || out.Topic != in.Topic {
		t.Fatalf("round trip changed the envelope:\n in %+v\nout %+v", in, out)
	}
	if out.Headers["traceparent"] != in.Headers["traceparent"] || out.Attempt() != 3 {
		t.Fatalf("headers = %v, attempt %d", out.Headers, out.Attempt())
	}
	if _, ok := out.Headers[kafkax.HeaderID]; ok {
		t.Fatal("envelope headers must not be duplicated into Headers")
	}
}

func TestPermanent(t *testing.T) {
	base := errors.New("bad payload")
	err := fmt.Errorf("handle: %w", kafkax.Permanent(base))
	if !kafkax.IsPermanent(err) || !errors.Is(err, base) {
		t.Fatal("Permanent must be detectable through wrapping and keep the cause")
	}
	if kafkax.IsPermanent(base) || kafkax.Permanent(nil) != nil {
		t.Fatal("plain errors are not permanent; Permanent(nil) is nil")
	}
}

// harness runs a consumer on a fresh topic and group.
type harness struct {
	t     *testing.T
	cfg   kafkax.ConsumerConfig
	prod  *kgo.Client
	stop  context.CancelFunc
	done  chan error
	topic string
}

func newHarness(t *testing.T, tune func(*kafkax.ConsumerConfig)) *harness {
	t.Helper()
	needKafka(t)
	topic := redpandatest.Unique(t.Name())
	cfg := kafkax.ConsumerConfig{
		Kafka: cluster.Config("test"), Group: "g", Topic: topic,
		MaxAttempts: 3, RetryDelay: 200 * time.Millisecond, HandlerTimeout: 5 * time.Second,
		Logger: testLogger(),
	}
	if tune != nil {
		tune(&cfg)
	}
	prod, err := kafkax.NewProducer(cluster.Config("test-producer"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(prod.Close)
	return &harness{t: t, cfg: cfg, prod: prod, topic: topic}
}

func (h *harness) start(handler kafkax.Handler) {
	h.t.Helper()
	c, err := kafkax.NewConsumer(h.cfg, handler)
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.stop, h.done = cancel, make(chan error, 1)
	go func() { h.done <- c.Run(ctx) }()
	h.t.Cleanup(h.shutdown)
}

func (h *harness) shutdown() {
	if h.stop == nil {
		return
	}
	h.stop()
	select {
	case err := <-h.done:
		if err != nil {
			h.t.Errorf("consumer: %v", err)
		}
	case <-time.After(20 * time.Second):
		h.t.Error("consumer did not stop")
	}
	h.stop = nil
}

func (h *harness) produce(msgs ...kafkax.Message) {
	h.t.Helper()
	if err := kafkax.EnsureTopics(h.t.Context(), h.cfg.Kafka, h.topic); err != nil {
		h.t.Fatal(err)
	}
	rs := make([]*kgo.Record, len(msgs))
	for i, m := range msgs {
		m.Topic = h.topic
		rs[i] = m.Record()
	}
	if err := h.prod.ProduceSync(h.t.Context(), rs...).FirstErr(); err != nil {
		h.t.Fatal(err)
	}
}

func msg(key string, i int) kafkax.Message {
	return kafkax.Message{ID: fmt.Sprintf("%s-%d", key, i), Type: "test", Key: key, Payload: []byte(strconv.Itoa(i))}
}

// waitFor polls cond until it holds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestConsumerKeepsOrderPerKey(t *testing.T) {
	h := newHarness(t, nil)
	var mu sync.Mutex
	seen := map[string][]int{}
	h.start(func(_ context.Context, m kafkax.Message) error {
		n, _ := strconv.Atoi(string(m.Payload))
		mu.Lock()
		seen[m.Key] = append(seen[m.Key], n)
		mu.Unlock()
		return nil
	})
	var msgs []kafkax.Message
	for i := range 20 {
		for _, k := range []string{"order-a", "order-b", "order-c"} {
			msgs = append(msgs, msg(k, i))
		}
	}
	h.produce(msgs...)
	waitFor(t, "all messages", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen["order-a"])+len(seen["order-b"])+len(seen["order-c"]) >= 60
	})
	mu.Lock()
	defer mu.Unlock()
	for k, got := range seen {
		for i, n := range got {
			if n != i {
				t.Fatalf("key %s delivered out of order: %v", k, got)
			}
		}
	}
}

func TestConsumerRetriesThenSucceeds(t *testing.T) {
	h := newHarness(t, nil)
	var mu sync.Mutex
	var attempts []int
	var gaps []time.Duration
	last := time.Time{}
	h.start(func(_ context.Context, m kafkax.Message) error {
		mu.Lock()
		defer mu.Unlock()
		attempts = append(attempts, m.Attempt())
		if !last.IsZero() {
			gaps = append(gaps, time.Since(last))
		}
		last = time.Now()
		if m.Attempt() < 3 {
			return errors.New("temporary failure")
		}
		return nil
	})
	h.produce(msg("k", 1))
	waitFor(t, "third attempt", func() bool { mu.Lock(); defer mu.Unlock(); return len(attempts) == 3 })
	mu.Lock()
	defer mu.Unlock()
	if attempts[0] != 1 || attempts[1] != 2 || attempts[2] != 3 {
		t.Fatalf("attempts = %v", attempts)
	}
	for _, g := range gaps {
		if g < h.cfg.RetryDelay {
			t.Fatalf("retried after %v, before the retry delay %v", g, h.cfg.RetryDelay)
		}
	}
}

func TestConsumerDeadLetters(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantAttempt string
	}{
		{"permanent error goes straight to the DLQ", kafkax.Permanent(errors.New("malformed payload")), "1"},
		{"retries exhausted", errors.New("still down"), "3"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			var mu sync.Mutex
			calls := 0
			h.start(func(context.Context, kafkax.Message) error {
				mu.Lock()
				calls++
				mu.Unlock()
				return tc.err
			})
			m := msg("order-x", 7)
			m.Headers = map[string]string{"traceparent": "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}
			h.produce(m)

			got, err := cluster.ReadAll(t.Context(), h.cfg.Topic+".g.dlq", 1, 30*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			d := got[0]
			if d.ID != m.ID || d.Key != m.Key || string(d.Payload) != "7" {
				t.Fatalf("DLQ record lost the original message: %+v", d)
			}
			if d.Headers[kafkax.HeaderOriginalTopic] != h.topic || d.Headers[kafkax.HeaderAttempt] != tc.wantAttempt ||
				d.Headers[kafkax.HeaderError] == "" || d.Headers["traceparent"] == "" {
				t.Fatalf("DLQ headers = %v", d.Headers)
			}
			mu.Lock()
			defer mu.Unlock()
			if want, _ := strconv.Atoi(tc.wantAttempt); calls != want {
				t.Fatalf("handler called %d times, want %d", calls, want)
			}
		})
	}
}

func TestConsumerRedeliversAfterShutdownMidBatch(t *testing.T) {
	h := newHarness(t, nil)
	var mu sync.Mutex
	seen := map[string]int{}
	record := func(m kafkax.Message) {
		mu.Lock()
		seen[m.ID]++
		mu.Unlock()
	}
	var msgs []kafkax.Message
	for i := range 30 {
		msgs = append(msgs, msg("same-key", i))
	}
	h.produce(msgs...)

	stopped := make(chan struct{})
	var once sync.Once
	h.start(func(_ context.Context, m kafkax.Message) error {
		record(m)
		if m.Payload[0] == '9' && len(m.Payload) == 1 { // message 9: simulate SIGTERM mid-batch
			once.Do(func() { h.stop(); close(stopped) })
		}
		return nil
	})
	<-stopped
	h.shutdown()

	// A new instance of the same group must pick up everything that was not committed.
	h.start(func(_ context.Context, m kafkax.Message) error { record(m); return nil })
	waitFor(t, "all 30 messages", func() bool { mu.Lock(); defer mu.Unlock(); return len(seen) == 30 })
}

func TestConsumerContinuesTheTrace(t *testing.T) {
	h := newHarness(t, nil)
	ctx, span := tracing.Tracer("test").Start(t.Context(), "produce")
	wantTrace, _ := tracing.IDs(ctx)
	span.End()
	m := msg("k", 1)
	m.Headers = map[string]string{}
	tracing.Inject(ctx, m.Headers)

	got := make(chan string, 1)
	h.start(func(ctx context.Context, _ kafkax.Message) error {
		id, _ := tracing.IDs(ctx)
		got <- id
		return nil
	})
	h.produce(m)
	select {
	case id := <-got:
		if id != wantTrace {
			t.Fatalf("handler trace = %q, want %q", id, wantTrace)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("message not handled")
	}
}
