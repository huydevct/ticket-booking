package outbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/outbox"
	"github.com/huydevct/ticket-booking/pkg/tracing"
)

var pool *pgxpool.Pool

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping outbox tests in -short mode (they need Docker)")
		os.Exit(0)
	}
	_, _ = tracing.Setup(context.Background(), "outbox-test")
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, "postgres:18.7-alpine", tcpostgres.WithDatabase("outbox_test"),
		tcpostgres.WithUsername("test"), tcpostgres.WithPassword("test"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := func() int {
		defer func() { _ = testcontainers.TerminateContainer(ctr) }()
		url, err := ctr.ConnectionString(ctx, "sslmode=disable")
		if err == nil {
			pool, err = pgxpool.New(ctx, url)
		}
		if err == nil {
			_, err = pool.Exec(ctx, outbox.SchemaSQL)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer pool.Close()
		return m.Run()
	}()
	os.Exit(code)
}

func reset(t *testing.T) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `TRUNCATE outbox_messages, inbox_messages`); err != nil {
		t.Fatal(err)
	}
}

// fakeProducer records what it publishes; failing makes every publish fail.
type fakeProducer struct {
	mu      sync.Mutex
	records []*kgo.Record
	failing bool
	calls   int
	block   chan struct{} // when set, ProduceSync waits on it
}

func (p *fakeProducer) ProduceSync(_ context.Context, rs ...*kgo.Record) kgo.ProduceResults {
	if p.block != nil {
		<-p.block
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	res := make(kgo.ProduceResults, len(rs))
	for i, r := range rs {
		res[i].Record = r
		if p.failing {
			res[i].Err = errors.New("broker unavailable")
			continue
		}
		p.records = append(p.records, r)
	}
	return res
}

func (p *fakeProducer) published() []kafkax.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]kafkax.Message, len(p.records))
	for i, r := range p.records {
		out[i] = kafkax.FromRecord(r)
	}
	return out
}

func newRelay(t *testing.T, p outbox.Producer, batch int) *outbox.Relay {
	t.Helper()
	r, err := outbox.NewRelay(outbox.RelayConfig{Pool: pool, Producer: p, LockID: 42, BatchSize: batch})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func enqueue(ctx context.Context, t *testing.T, msgs ...outbox.Message) {
	t.Helper()
	w := outbox.Writer{Source: "test"}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return w.Enqueue(ctx, tx, msgs...) })
	if err != nil {
		t.Fatal(err)
	}
}

func unpublished(t *testing.T) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox_messages WHERE published_at IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRelayPublishesInOrderAndMarksRows(t *testing.T) {
	reset(t)
	ctx, span := tracing.Tracer("test").Start(logx.WithRequestID(t.Context(), "req-1"), "confirm")
	traceID, _ := tracing.IDs(ctx)
	for i := range 25 {
		enqueue(ctx, t, outbox.Message{Topic: "orders", Key: "order-" + strconv.Itoa(i%3), Type: "t", Payload: []byte(strconv.Itoa(i))})
	}
	span.End()

	p := &fakeProducer{}
	r := newRelay(t, p, 10)
	for _, want := range []int{10, 10, 5, 0} {
		n, err := r.PublishBatch(t.Context())
		if err != nil || n != want {
			t.Fatalf("PublishBatch = %d, %v; want %d", n, err, want)
		}
	}
	got := p.published()
	if len(got) != 25 || unpublished(t) != 0 {
		t.Fatalf("published %d, unpublished %d", len(got), unpublished(t))
	}
	ids := map[string]bool{}
	for i, m := range got {
		if string(m.Payload) != strconv.Itoa(i) {
			t.Fatalf("message %d has payload %s: not in insertion order", i, m.Payload)
		}
		if m.Source != "test" || m.ContentType != kafkax.ContentTypeJSON || m.Headers[kafkax.HeaderRequestID] != "req-1" {
			t.Fatalf("envelope = %+v", m)
		}
		if tp := m.Headers["traceparent"]; len(tp) < 35 || tp[3:35] != traceID {
			t.Fatalf("traceparent %q does not carry trace %s", tp, traceID)
		}
		ids[m.ID] = true
	}
	if len(ids) != 25 {
		t.Fatal("message IDs must be unique")
	}
}

func TestEnqueueIsPartOfTheTransaction(t *testing.T) {
	reset(t)
	w := outbox.Writer{Source: "test"}
	boom := errors.New("business rule failed")
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if err := w.Enqueue(t.Context(), tx, outbox.Message{Topic: "t", Key: "k", Type: "x", Payload: []byte("{}")}); err != nil {
			return err
		}
		return boom // the state change fails → the message must disappear with it
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if n := unpublished(t); n != 0 {
		t.Fatalf("rolled back transaction left %d outbox rows", n)
	}
	if err := w.Enqueue(t.Context(), pool, outbox.Message{Topic: "t", Type: "x"}); err == nil {
		t.Fatal("a message without key must be rejected")
	}
}

func TestRelayKeepsRowsWhenKafkaFails(t *testing.T) {
	reset(t)
	enqueue(t.Context(), t, outbox.Message{Topic: "t", Key: "k", Type: "x", Payload: []byte("1")})
	p := &fakeProducer{failing: true}
	r := newRelay(t, p, 10)
	if _, err := r.PublishBatch(t.Context()); err == nil {
		t.Fatal("expected an error while Kafka is down")
	}
	if unpublished(t) != 1 {
		t.Fatal("a failed publish must leave the row unpublished")
	}
	p.failing = false
	if n, err := r.PublishBatch(t.Context()); err != nil || n != 1 {
		t.Fatalf("after recovery: %d, %v", n, err)
	}
}

func TestOnlyOneRelayPublishesAtATime(t *testing.T) {
	reset(t)
	enqueue(t.Context(), t, outbox.Message{Topic: "t", Key: "k", Type: "x", Payload: []byte("1")})
	slow := &fakeProducer{block: make(chan struct{})}
	first := newRelay(t, slow, 10)
	second := newRelay(t, &fakeProducer{}, 10)

	done := make(chan error, 1)
	go func() { _, err := first.PublishBatch(t.Context()); done <- err }()
	// Wait until the first relay holds the lock and is publishing.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var held bool
		if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND objid = 42)`).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first relay never took the lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n, err := second.PublishBatch(t.Context()); err != nil || n != 0 {
		t.Fatalf("second relay published %d (%v) while the first held the lock", n, err)
	}
	close(slow.block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(slow.published()) != 1 {
		t.Fatal("the first relay should have published the message")
	}
}

func TestRelayRunDrainsInBackground(t *testing.T) {
	reset(t)
	p := &fakeProducer{}
	r := newRelay(t, p, 5)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	for i := range 12 {
		enqueue(t.Context(), t, outbox.Message{Topic: "t", Key: "k", Type: "x", Payload: []byte(strconv.Itoa(i))})
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(p.published()) < 12 {
		if time.Now().After(deadline) {
			t.Fatalf("relay published %d of 12", len(p.published()))
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var payloads []string
	for _, m := range p.published() {
		payloads = append(payloads, string(m.Payload))
	}
	want := []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"}
	if !slices.Equal(payloads, want) {
		t.Fatalf("order = %v", payloads)
	}
}

func TestInboxClaim(t *testing.T) {
	reset(t)
	now := time.Now()
	ok, err := outbox.Claim(t.Context(), pool, "booking.saga", "m1", now)
	if err != nil || !ok {
		t.Fatalf("first claim = %v, %v", ok, err)
	}
	ok, err = outbox.Claim(t.Context(), pool, "booking.saga", "m1", now)
	if err != nil || ok {
		t.Fatalf("duplicate claim = %v, %v; want false", ok, err)
	}
	ok, err = outbox.Claim(t.Context(), pool, "another-consumer", "m1", now)
	if err != nil || !ok {
		t.Fatalf("another consumer must be able to claim the same message: %v, %v", ok, err)
	}

	// A claim made in a rolled-back transaction does not count: the message is handled again.
	_ = pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if ok, err := outbox.Claim(t.Context(), tx, "booking.saga", "m2", now); err != nil || !ok {
			t.Fatalf("claim in tx = %v, %v", ok, err)
		}
		return errors.New("handler failed")
	})
	if ok, err := outbox.Claim(t.Context(), pool, "booking.saga", "m2", now); err != nil || !ok {
		t.Fatalf("claim after rollback = %v, %v; want true", ok, err)
	}
}

func TestInboxClaimConcurrentDuplicates(t *testing.T) {
	reset(t)
	const n = 10
	var wins sync.WaitGroup
	results := make(chan bool, n)
	start := make(chan struct{})
	for range n {
		wins.Go(func() {
			<-start
			ok, err := outbox.Claim(context.Background(), pool, "c", "same", time.Now())
			if err != nil {
				t.Error(err)
			}
			results <- ok
		})
	}
	close(start)
	wins.Wait()
	close(results)
	won := 0
	for ok := range results {
		if ok {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("%d concurrent deliveries claimed the message, want exactly 1", won)
	}
}

func TestEnqueueStoresHeadersAsJSON(t *testing.T) {
	reset(t)
	enqueue(logx.WithRequestID(t.Context(), "abc"), t, outbox.Message{Topic: "t", Key: "k", Type: "x", Payload: []byte(`{"a":1}`)})
	var raw []byte
	if err := pool.QueryRow(t.Context(), `SELECT headers FROM outbox_messages`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var h map[string]string
	if err := json.Unmarshal(raw, &h); err != nil || h[kafkax.HeaderRequestID] != "abc" || h[kafkax.HeaderSource] != "test" {
		t.Fatalf("headers = %s (%v)", raw, err)
	}
}
