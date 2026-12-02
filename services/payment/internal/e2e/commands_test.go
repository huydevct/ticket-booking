package e2e

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/messaging"
	"github.com/huydevct/ticket-booking/services/payment/internal/mockbank"
)

// The payment side of the checkout saga: booking's commands in, payment events out (outbox).
// The handler is called directly, as the Kafka consumer does; the Kafka plumbing itself is tested
// in pkg/kafkax and by booking's pipeline test.

type order struct {
	ID       string
	Customer string
	Amount   int64
}

func newOrder(amount int64) order {
	return order{ID: uuid.NewString(), Customer: uuid.NewString(), Amount: amount}
}

func (o order) charge() *paymentv1.ChargeRequested {
	return &paymentv1.ChargeRequested{OrderId: o.ID, CustomerId: o.Customer, Amount: &paymentv1.Money{Amount: o.Amount, Currency: "VND"}}
}

func (o order) refund(reason string) *paymentv1.RefundRequested {
	return &paymentv1.RefundRequested{OrderId: o.ID, CustomerId: o.Customer, Amount: &paymentv1.Money{Amount: o.Amount, Currency: "VND"}, Reason: reason}
}

// command delivers a command to the payment worker's handler and returns its error.
func (e *env) command(ctx context.Context, m proto.Message) error {
	e.t.Helper()
	payload, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	if err != nil {
		e.t.Fatal(err)
	}
	return messaging.CommandsHandler(e.srv.Service, discard)(ctx, kafkax.Message{
		ID: uuid.NewString(), Type: messaging.TypeOf(m), Payload: payload,
	})
}

func (e *env) mustCommand(m proto.Message) {
	e.t.Helper()
	if err := e.command(context.Background(), m); err != nil {
		e.t.Fatalf("%s: %v", messaging.TypeOf(m), err)
	}
}

type event struct {
	Type    string
	Payload map[string]any
	Headers map[string]string
}

// events returns the payment events written for an order, oldest first.
func (e *env) events(orderID string) []event {
	e.t.Helper()
	rows, err := testDB.Pool.Query(context.Background(),
		`SELECT type, payload, headers FROM outbox_messages WHERE key = $1 AND topic = $2 ORDER BY id`,
		orderID, messaging.TopicPaymentEvents)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []event
	for rows.Next() {
		var ev event
		var payload, headers []byte
		if err := rows.Scan(&ev.Type, &payload, &headers); err != nil {
			e.t.Fatal(err)
		}
		if err := json.Unmarshal(payload, &ev.Payload); err != nil {
			e.t.Fatal(err)
		}
		if err := json.Unmarshal(headers, &ev.Headers); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func types(evs []event) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = ev.Type
	}
	return out
}

const (
	evSucceeded = "payment.v1.PaymentSucceeded"
	evFailed    = "payment.v1.PaymentFailed"
	evRefunded  = "payment.v1.PaymentRefunded"
)

func TestChargeRequestedAnnouncesTheOutcome(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
	o := newOrder(990_000)

	e.mustCommand(o.charge())
	evs := e.events(o.ID)
	if len(evs) != 1 || evs[0].Type != evSucceeded {
		t.Fatalf("events = %v", types(evs))
	}
	amount, _ := evs[0].Payload["amount"].(map[string]any)
	if evs[0].Payload["order_id"] != o.ID || evs[0].Payload["payment_id"] == "" || amount["amount"] != "990000" {
		t.Fatalf("PaymentSucceeded = %v", evs[0].Payload)
	}
	if n := len(e.ledger(paymentID(evs[0]))); n != 2 {
		t.Fatalf("ledger entries = %d, want 2", n)
	}

	// The saga re-sends the command after a timeout (or Kafka re-delivers it): same answer, no new charge.
	e.mustCommand(o.charge())
	if got := types(e.events(o.ID)); len(got) != 2 || got[1] != evSucceeded {
		t.Fatalf("events = %v", got)
	}
	if n := len(e.bank.Charges()); n != 1 {
		t.Fatalf("bank charges = %d, want 1", n)
	}
}

func TestChargeRequestedDeclined(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
	o := newOrder(60_000_000) // above the mock bank's decline limit

	e.mustCommand(o.charge())
	evs := e.events(o.ID)
	if len(evs) != 1 || evs[0].Type != evFailed || evs[0].Payload["reason"] != "insufficient_funds" {
		t.Fatalf("events = %+v", evs)
	}
}

func TestChargeRequestedWhileTheBankIsDown(t *testing.T) {
	down := mockbank.TestFaults()
	down.FailBeforeRate, down.FailAfterRate, down.HangRate = 1, 0, 0
	e := newEnv(t, options{faults: down, maxAttempts: 2})
	o := newOrder(990_000)

	// Transient: the consumer retries it (retry topic), it does not dead-letter it.
	err := e.command(context.Background(), o.charge())
	if err == nil || kafkax.IsPermanent(err) {
		t.Fatalf("err = %v, want a transient error", err)
	}
	if evs := e.events(o.ID); len(evs) != 0 {
		t.Fatalf("an unknown outcome must not be announced: %v", types(evs))
	}

	// The bank comes back; the retried command settles the payment.
	if err := e.bank.SetFaults(mockbank.Faults{}); err != nil {
		t.Fatal(err)
	}
	e.mustCommand(o.charge())
	if got := types(e.events(o.ID)); len(got) != 1 || got[0] != evSucceeded {
		t.Fatalf("events = %v", got)
	}
}

func TestAbandonedPaymentIsAnnounced(t *testing.T) {
	down := mockbank.TestFaults()
	down.FailBeforeRate, down.FailAfterRate, down.HangRate = 1, 0, 0
	e := newEnv(t, options{faults: down, maxAttempts: 1})
	o := newOrder(990_000)
	if err := e.command(context.Background(), o.charge()); err == nil {
		t.Fatal("charge succeeded against a bank that is down")
	}

	// The bank never saw it; much later reconciliation gives up on it — and tells the saga.
	if err := e.bank.SetFaults(mockbank.Faults{}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(2 * time.Hour)
	if _, err := e.reconciler.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	evs := e.events(o.ID)
	if len(evs) != 1 || evs[0].Type != evFailed || evs[0].Payload["reason"] != "abandoned" {
		t.Fatalf("events = %+v", evs)
	}
}

func TestRefundRequested(t *testing.T) {
	t.Run("of a succeeded payment: refunds it", func(t *testing.T) {
		e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
		o := newOrder(990_000)
		e.mustCommand(o.charge())
		e.mustCommand(o.refund("seats_lost"))
		e.mustCommand(o.refund("seats_lost")) // re-sent: announced again, refunded once
		if got := types(e.events(o.ID)); len(got) != 3 || got[1] != evRefunded || got[2] != evRefunded {
			t.Fatalf("events = %v", got)
		}
		if n := len(e.ledger(paymentID(e.events(o.ID)[0]))); n != 4 {
			t.Fatalf("ledger entries = %d, want 4 (charge + refund)", n)
		}
	})

	t.Run("of a failed payment: nothing to give back", func(t *testing.T) {
		e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
		o := newOrder(60_000_000)
		e.mustCommand(o.charge())
		e.mustCommand(o.refund("payment_timeout"))
		if got := types(e.events(o.ID)); len(got) != 2 || got[1] != evFailed {
			t.Fatalf("events = %v", got)
		}
	})

	t.Run("before any charge: a tombstone stops a late charge", func(t *testing.T) {
		e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
		o := newOrder(990_000)
		e.mustCommand(o.refund("payment_timeout"))
		evs := e.events(o.ID)
		if len(evs) != 1 || evs[0].Type != evFailed || evs[0].Payload["reason"] != "cancelled" {
			t.Fatalf("events = %+v", evs)
		}
		// The charge command arrives late (it sat in the retry topic): it must not charge.
		e.mustCommand(o.charge())
		if n := len(e.bank.Charges()); n != 0 {
			t.Fatalf("a cancelled order was charged (%d bank charges)", n)
		}
		if got := types(e.events(o.ID)); len(got) != 2 || got[1] != evFailed {
			t.Fatalf("events = %v", got)
		}
	})

	t.Run("while the charge outcome is unknown: deferred", func(t *testing.T) {
		hang := mockbank.TestFaults()
		hang.FailBeforeRate, hang.FailAfterRate, hang.HangRate = 0, 0, 1
		e := newEnv(t, options{faults: hang, attemptTimeout: 100 * time.Millisecond, maxAttempts: 1})
		o := newOrder(990_000)
		if err := e.command(context.Background(), o.charge()); err == nil {
			t.Fatal("charge against a hanging bank succeeded")
		}
		if err := e.command(context.Background(), o.refund("payment_timeout")); err != nil {
			t.Fatalf("a deferred refund is not an error (the saga asks again): %v", err)
		}
		if evs := e.events(o.ID); len(evs) != 0 {
			t.Fatalf("events = %v", types(evs))
		}

		// Reconciliation settles the charge (the bank did charge); the saga's next request refunds it.
		if err := e.bank.SetFaults(mockbank.Faults{}); err != nil {
			t.Fatal(err)
		}
		e.clock.Advance(time.Minute)
		if _, err := e.reconciler.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		e.mustCommand(o.refund("payment_timeout"))
		if got := types(e.events(o.ID)); len(got) != 2 || got[0] != evSucceeded || got[1] != evRefunded {
			t.Fatalf("events = %v", got)
		}
	})
}

func TestBadCommandsArePermanent(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
	o := newOrder(990_000)
	e.mustCommand(o.charge())

	bad := map[string]proto.Message{
		"invalid order id":     &paymentv1.ChargeRequested{OrderId: "nope", CustomerId: o.Customer, Amount: o.charge().GetAmount()},
		"invalid currency":     &paymentv1.ChargeRequested{OrderId: uuid.NewString(), CustomerId: o.Customer, Amount: &paymentv1.Money{Amount: 1, Currency: "vnd!"}},
		"conflicting amount":   &paymentv1.ChargeRequested{OrderId: o.ID, CustomerId: o.Customer, Amount: &paymentv1.Money{Amount: 1, Currency: "VND"}},
		"conflicting customer": &paymentv1.ChargeRequested{OrderId: o.ID, CustomerId: uuid.NewString(), Amount: o.charge().GetAmount()},
	}
	for name, m := range bad {
		if err := e.command(context.Background(), m); !kafkax.IsPermanent(err) {
			t.Errorf("%s: err = %v, want permanent (dead-letter, retrying cannot help)", name, err)
		}
	}
	if err := messaging.CommandsHandler(e.srv.Service, discard)(context.Background(), kafkax.Message{
		Type: messaging.TypeOf(&paymentv1.ChargeRequested{}), Payload: []byte("{not json"),
	}); !kafkax.IsPermanent(err) {
		t.Errorf("malformed payload: %v", err)
	}
	// Unknown types are skipped (forward compatibility), not failed.
	if err := messaging.CommandsHandler(e.srv.Service, discard)(context.Background(), kafkax.Message{
		Type: "payment.v1.SomethingNew", Payload: []byte("{}"),
	}); err != nil {
		t.Errorf("unknown type: %v", err)
	}
}

func TestEventsContinueTheTraceOfTheCommand(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
	o := newOrder(990_000)

	// The consumer puts the trace of the Kafka message into ctx; the event written while handling
	// it carries the same trace ID back to booking.
	traceID := trace.TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36}
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8}, TraceFlags: trace.FlagsSampled,
	}))
	if err := e.command(ctx, o.charge()); err != nil {
		t.Fatal(err)
	}
	evs := e.events(o.ID)
	if len(evs) != 1 || len(evs[0].Headers["traceparent"]) < 35 || evs[0].Headers["traceparent"][3:35] != traceID.String() {
		t.Fatalf("event headers = %v, want trace %s", evs[0].Headers, traceID)
	}
}

func paymentID(ev event) string {
	id, _ := ev.Payload["payment_id"].(string)
	return id
}
