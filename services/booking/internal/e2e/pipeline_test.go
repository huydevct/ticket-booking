package e2e_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/encoding/protojson"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	bookingv1 "github.com/huydevct/ticket-booking/gen/go/booking/v1"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/messaging"
	"github.com/huydevct/ticket-booking/services/booking/internal/config"
	"github.com/huydevct/ticket-booking/services/booking/internal/server"
)

// TestCheckoutThroughKafka runs the real worker against Redpanda:
//
//	confirm → outbox → relay → payment.commands → (fake payment) → payment.events → consumer → saga
//
// The payment service itself is replaced by the test, which reads the command and answers with an
// event; the real payment side is tested in services/payment and end to end by `make chaos-saga`.
func TestCheckoutThroughKafka(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()

	kcfg := config.Kafka{Brokers: testKafka.Brokers, Partitions: 3, ConsumerMaxAttempts: 2, ConsumerRetryDelay: 200 * time.Millisecond}
	if err := server.EnsureTopics(ctx, kcfg); err != nil {
		t.Fatal(err)
	}
	producer, err := kafkax.NewProducer(server.KafkaConfig(kcfg))
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Close()
	worker, err := server.NewWorker(server.WorkerDeps{
		Config: config.Worker{
			Interval: time.Second, BatchSize: 100, Saga: sagaCfg, Kafka: kcfg,
			Outbox: config.Outbox{PollInterval: 20 * time.Millisecond, BatchSize: 100},
		},
		Pool: testDB.Pool, Producer: producer, Clock: e.clock, Logger: testLogger(), Registry: prometheus.NewRegistry(),
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { worker.Run(runCtx); close(done) }()
	defer func() { stop(); <-done }()

	eventID, seats := e.publishedEvent(e.admin(), 1)
	alice := e.user("alice@example.com")
	order := e.placeOrder(alice, "a1", eventID, seats[0])
	r := e.confirm(alice, order.ID)
	expectStatus(t, r, http.StatusAccepted)
	traceID := r.header.Get("X-Trace-ID")

	// The relay publishes the command, keyed by order (per-order ordering), with the HTTP trace.
	cmds, err := testKafka.ReadAll(ctx, messaging.TopicPaymentCommands, 1, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cmd := cmds[0]
	if cmd.Type != typeCharge || cmd.Key != order.ID || cmd.ID == "" || cmd.Source != "booking" {
		t.Fatalf("command = %+v", cmd)
	}
	if tp := cmd.Headers["traceparent"]; len(tp) < 35 || tp[3:35] != traceID {
		t.Fatalf("traceparent = %q, want trace %s", tp, traceID)
	}
	waitFor(t, 10*time.Second, "outbox row marked published", func() bool {
		var pending int
		_ = testDB.Pool.QueryRow(ctx, `SELECT count(*) FROM outbox_messages WHERE published_at IS NULL`).Scan(&pending)
		return pending == 0
	})

	// Payment answers, continuing the trace — and Kafka delivers the event twice.
	ev := kafkax.Message{
		ID: uuid.NewString(), Type: "payment.v1.PaymentSucceeded", Source: "payment", Time: time.Now(),
		Topic: messaging.TopicPaymentEvents, Key: order.ID, ContentType: kafkax.ContentTypeJSON,
		Payload: []byte(`{"order_id":"` + order.ID + `","payment_id":"` + uuid.NewString() + `","amount":{"amount":"1000000","currency":"VND"}}`),
		Headers: map[string]string{"traceparent": cmd.Headers["traceparent"]},
	}
	if err := producer.ProduceSync(ctx, ev.Record(), ev.Record()).FirstErr(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "order confirmed", func() bool { return e.order(alice, order.ID).Status == "confirmed" })

	// One trace from the confirm request to the saga step: request span → outbox publish span
	// (it lasts as long as the command waited in the outbox) → payment … → consume span of the event.
	var publish, consume sdktrace.ReadOnlySpan
	waitFor(t, 10*time.Second, "saga spans", func() bool {
		for _, s := range traceSpans(traceID) {
			switch s.Name() {
			case "publish " + typeCharge:
				publish = s
			case "consume payment.v1.PaymentSucceeded":
				consume = s
			}
		}
		return publish != nil && consume != nil
	})
	if publish.SpanKind() != trace.SpanKindProducer || consume.Parent().SpanID() != publish.SpanContext().SpanID() {
		t.Fatalf("consume span is not a child of the publish span: %v → %v", publish.SpanContext(), consume.Parent())
	}
	if st := e.seatStatus(eventID); st[seats[0]] != "sold" {
		t.Fatalf("seat = %s", st[seats[0]])
	}
	// Every seat status change was published for the realtime service, keyed by event, in order:
	// held (order placed), then sold (payment succeeded), with increasing versions.
	seatEvents, err := testKafka.ReadAll(ctx, messaging.TopicSeatEvents, 2, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"held", "sold"} {
		var m bookingv1.SeatsChanged
		if err := protojson.Unmarshal(seatEvents[i].Payload, &m); err != nil {
			t.Fatal(err)
		}
		if seatEvents[i].Key != eventID || seatEvents[i].Type != "booking.v1.SeatsChanged" || len(m.GetSeats()) != 1 ||
			m.GetSeats()[0].GetSeatId() != seats[0] || m.GetSeats()[0].GetStatus() != want || m.GetSeats()[0].GetVersion() != int64(i+1) {
			t.Fatalf("seat event %d = %+v %v, want %s v%d", i, seatEvents[i], &m, want, i+1)
		}
	}

	waitFor(t, 10*time.Second, "event recorded once in the inbox", func() bool {
		var n int
		_ = testDB.Pool.QueryRow(ctx, `SELECT count(*) FROM inbox_messages WHERE message_id = $1`, ev.ID).Scan(&n)
		return n == 1
	})

	// A malformed event cannot be fixed by retrying: it goes straight to the dead-letter topic,
	// and the partition moves on.
	poison := ev
	poison.ID, poison.Payload = uuid.NewString(), []byte("{not json")
	if err := producer.ProduceSync(ctx, poison.Record()).FirstErr(); err != nil {
		t.Fatal(err)
	}
	dlq, err := testKafka.ReadAll(ctx, messaging.TopicPaymentEvents+"."+messaging.SagaConsumerGroup+".dlq", 1, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if dlq[0].ID != poison.ID || dlq[0].Headers[kafkax.HeaderError] == "" {
		t.Fatalf("dead letter = %+v", dlq[0])
	}
}

// waitFor polls cond until it holds or the timeout passes.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
