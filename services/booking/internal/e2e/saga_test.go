package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/messaging"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// ---- test doubles ----

// noProducer stands in for Kafka in tests that drive the saga directly: the outbox rows stay in
// the table, where the tests read them.
type noProducer struct{}

func (noProducer) ProduceSync(context.Context, ...*kgo.Record) kgo.ProduceResults { return nil }

// paymentStatuses is the payment service as seen by the saga's timeout check (gRPC GetPayment).
type paymentStatuses struct {
	mu       sync.Mutex
	byOrder  map[string]app.PaymentResult
	calls    int
	failWith error
}

func (p *paymentStatuses) set(orderID string, res app.PaymentResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byOrder == nil {
		p.byOrder = map[string]app.PaymentResult{}
	}
	p.byOrder[orderID] = res
}

func (p *paymentStatuses) GetPayment(_ context.Context, orderID uuid.UUID) (app.PaymentResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.failWith != nil {
		return app.PaymentResult{}, p.failWith
	}
	res, ok := p.byOrder[orderID.String()]
	if !ok {
		return app.PaymentResult{}, domain.NotFound("payment")
	}
	return res, nil
}

// ---- helpers ----

// placeOrder places an order for the given seats and returns it.
func (e *env) placeOrder(token, key, eventID string, seats ...string) orderBody {
	e.t.Helper()
	r := e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats...), bearer(token), header("Idempotency-Key", key))
	expectStatus(e.t, r, http.StatusCreated)
	var o orderBody
	r.json(e.t, &o)
	return o
}

func (e *env) confirm(token, orderID string, opts ...opt) response {
	e.t.Helper()
	return e.do(http.MethodPost, "/v1/orders/"+orderID+"/confirm", nil, append(opts, bearer(token))...)
}

func (e *env) order(token, orderID string) orderBody {
	e.t.Helper()
	r := e.do(http.MethodGet, "/v1/orders/"+orderID, nil, bearer(token))
	expectStatus(e.t, r, http.StatusOK)
	var o orderBody
	r.json(e.t, &o)
	return o
}

// pay delivers a payment event to the saga, as the Kafka consumer would. It returns the message ID.
func (e *env) pay(orderID string, outcome app.PaymentOutcome, reason string) string {
	e.t.Helper()
	id := uuid.NewString()
	e.deliver(app.PaymentEvent{MessageID: id, OrderID: uuid.MustParse(orderID), PaymentID: "pay-" + orderID[:8], Outcome: outcome, Reason: reason})
	return id
}

func (e *env) deliver(ev app.PaymentEvent) {
	e.t.Helper()
	if err := e.worker.Saga.HandlePaymentEvent(e.t.Context(), ev); err != nil {
		e.t.Fatalf("handle %s: %v", ev.Outcome, err)
	}
}

// timeouts advances the clock and runs the saga's timeout check.
func (e *env) timeouts(advance time.Duration) {
	e.t.Helper()
	e.clock.Advance(advance)
	if _, err := e.worker.Saga.HandleTimeouts(e.t.Context(), 100); err != nil {
		e.t.Fatal(err)
	}
}

type outboxRow struct {
	Type    string
	Key     string
	Payload map[string]any
	Headers map[string]string
}

// commands returns the outbox messages of an order, oldest first.
func (e *env) commands(orderID string) []outboxRow {
	e.t.Helper()
	rows, err := testDB.Pool.Query(e.t.Context(),
		`SELECT type, key, payload, headers FROM outbox_messages WHERE key = $1 ORDER BY id`, orderID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		var payload, headers []byte
		if err := rows.Scan(&r.Type, &r.Key, &payload, &headers); err != nil {
			e.t.Fatal(err)
		}
		if err := json.Unmarshal(payload, &r.Payload); err != nil {
			e.t.Fatal(err)
		}
		if err := json.Unmarshal(headers, &r.Headers); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func commandTypes(rows []outboxRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Type
	}
	return out
}

type sagaRow struct {
	State    string
	Attempts int
	Deadline time.Time
}

func (e *env) saga(orderID string) sagaRow {
	e.t.Helper()
	var s sagaRow
	if err := testDB.Pool.QueryRow(e.t.Context(), `SELECT state, attempts, deadline_at FROM order_sagas WHERE order_id = $1`, orderID).
		Scan(&s.State, &s.Attempts, &s.Deadline); err != nil {
		e.t.Fatal(err)
	}
	return s
}

const (
	typeCharge = "payment.v1.ChargeRequested"
	typeRefund = "payment.v1.RefundRequested"
)

// checkout prepares a confirming order: an event with seats, a buyer, an order, confirm (202).
func checkout(t *testing.T, e *env, nSeats int) (buyer, eventID string, seats []string, order orderBody) {
	t.Helper()
	eventID, seats = e.publishedEvent(e.admin(), nSeats)
	buyer = e.user("alice@example.com")
	order = e.placeOrder(buyer, "a1", eventID, seats[0])
	expectStatus(t, e.confirm(buyer, order.ID), http.StatusAccepted)
	return buyer, eventID, seats, order
}

// ---- tests ----

func TestConfirmStartsTheSaga(t *testing.T) {
	e := newEnv(t)
	eventID, seats := e.publishedEvent(e.admin(), 3)
	alice := e.user("alice@example.com")
	order := e.placeOrder(alice, "a1", eventID, seats[0], seats[1])

	// Confirm near the end of the 10-minute hold: the saga must extend it.
	e.clock.Advance(9 * time.Minute)
	confirmedAt := e.clock.Now()
	r := e.confirm(alice, order.ID, header("X-Request-ID", "req-confirm-1"))
	expectStatus(t, r, http.StatusAccepted)
	var got orderBody
	r.json(t, &got)
	if got.Status != "confirming" || r.header.Get("Location") != "/v1/orders/"+order.ID {
		t.Fatalf("confirm = %+v, Location %q", got, r.header.Get("Location"))
	}

	// One transaction: order confirming + saga + ChargeRequested in the outbox.
	cmds := e.commands(order.ID)
	if len(cmds) != 1 || cmds[0].Type != typeCharge {
		t.Fatalf("outbox = %v", commandTypes(cmds))
	}
	c := cmds[0]
	amount, _ := c.Payload["amount"].(map[string]any)
	if c.Payload["order_id"] != order.ID || amount["currency"] != "VND" || amount["amount"] != "1000000" {
		t.Fatalf("ChargeRequested = %v", c.Payload)
	}
	// The command carries the request ID and the trace of the HTTP request that caused it.
	if c.Headers["x-request-id"] != "req-confirm-1" || len(c.Headers["traceparent"]) < 35 ||
		c.Headers["traceparent"][3:35] != r.header.Get("X-Trace-ID") {
		t.Fatalf("headers = %v, X-Trace-ID %q", c.Headers, r.header.Get("X-Trace-ID"))
	}
	if s := e.saga(order.ID); s.State != "awaiting_payment" || s.Attempts != 1 || !s.Deadline.Equal(confirmedAt.Add(sagaCfg.StepTimeout)) {
		t.Fatalf("saga = %+v", s)
	}

	// The hold is extended for the whole saga (every attempt + one step), so the seats cannot be
	// reclaimed meanwhile.
	if want := confirmedAt.Add(sagaCfg.StepTimeout * time.Duration(sagaCfg.MaxAttempts+1)); !got.ExpiresAt.Equal(want) {
		t.Fatalf("expires_at = %v, want %v", got.ExpiresAt, want)
	}
	e.clock.Advance(90 * time.Second) // past the original 10-minute hold
	if st := e.seatStatus(eventID); st[seats[0]] != "held" {
		t.Fatalf("seat during the saga = %s, want held", st[seats[0]])
	}
	if n, _ := e.srv.Expirer.ExpireDue(t.Context(), 10); n != 0 {
		t.Fatal("the expiry worker must not touch a confirming order")
	}

	// Confirming again is safe: same answer, no second command.
	expectStatus(t, e.confirm(alice, order.ID), http.StatusAccepted)
	if n := len(e.commands(order.ID)); n != 1 {
		t.Fatalf("repeated confirm wrote %d commands", n)
	}
	// While the saga runs the order cannot be cancelled.
	expectStatus(t, e.do(http.MethodPost, "/v1/orders/"+order.ID+"/cancel", nil, bearer(alice)), http.StatusConflict)
}

func TestPaymentSucceededConfirmsTheOrder(t *testing.T) {
	e := newEnv(t)
	alice, eventID, seats, order := checkout(t, e, 1)

	msgID := e.pay(order.ID, app.OutcomeSucceeded, "")
	if o := e.order(alice, order.ID); o.Status != "confirmed" {
		t.Fatalf("order = %s", o.Status)
	}
	if st := e.seatStatus(eventID); st[seats[0]] != "sold" {
		t.Fatalf("seat = %s", st[seats[0]])
	}
	if s := e.saga(order.ID); s.State != "completed" {
		t.Fatalf("saga = %s", s.State)
	}
	expectStatus(t, e.confirm(alice, order.ID), http.StatusOK)

	// Duplicates: the same message again (inbox), or the same outcome in a new message (state machine).
	e.deliver(app.PaymentEvent{MessageID: msgID, OrderID: uuid.MustParse(order.ID), Outcome: app.OutcomeFailed})
	e.pay(order.ID, app.OutcomeSucceeded, "")
	e.pay(order.ID, app.OutcomeFailed, "late")
	if o := e.order(alice, order.ID); o.Status != "confirmed" {
		t.Fatalf("a duplicate or late event changed a confirmed order: %s", o.Status)
	}
	if n := len(e.commands(order.ID)); n != 1 {
		t.Fatalf("a finished saga must not send commands, outbox has %d", n)
	}
}

func TestPaymentFailedFailsTheOrder(t *testing.T) {
	e := newEnv(t)
	alice, eventID, seats, order := checkout(t, e, 1)

	e.pay(order.ID, app.OutcomeFailed, "insufficient_funds")
	o := e.order(alice, order.ID)
	if o.Status != "failed" || o.FailureReason != "payment_declined:insufficient_funds" {
		t.Fatalf("order = %+v", o)
	}
	if st := e.seatStatus(eventID); st[seats[0]] != "available" {
		t.Fatalf("seats of a failed order must be released, got %s", st[seats[0]])
	}
	if s := e.saga(order.ID); s.State != "aborted" {
		t.Fatalf("saga = %s", s.State)
	}
	// Nothing was charged: no refund.
	if got := commandTypes(e.commands(order.ID)); len(got) != 1 {
		t.Fatalf("outbox = %v", got)
	}
	expectStatus(t, e.confirm(alice, order.ID), http.StatusConflict)
}

func TestSagaStepTimeouts(t *testing.T) {
	e := newEnv(t)
	alice, eventID, seats, order := checkout(t, e, 1)

	// Not due yet: nothing happens.
	e.timeouts(sagaCfg.StepTimeout - time.Second)
	if s := e.saga(order.ID); s.Attempts != 1 {
		t.Fatalf("saga acted before its deadline: %+v", s)
	}

	// Each timeout re-sends the (idempotent) charge, up to MaxAttempts.
	e.timeouts(time.Second)
	e.timeouts(sagaCfg.StepTimeout)
	if s := e.saga(order.ID); s.State != "awaiting_payment" || s.Attempts != 3 {
		t.Fatalf("saga = %+v", s)
	}
	if got := commandTypes(e.commands(order.ID)); len(got) != 3 || got[2] != typeCharge {
		t.Fatalf("outbox = %v", got)
	}
	if e.payments.calls != 2 {
		t.Fatalf("each timeout must ask payment first; asked %d times", e.payments.calls)
	}

	// Attempts used up: compensate — fail the order, release the seats, request a refund.
	e.timeouts(sagaCfg.StepTimeout)
	o := e.order(alice, order.ID)
	if o.Status != "failed" || o.FailureReason != "payment_timeout" {
		t.Fatalf("order = %+v", o)
	}
	if st := e.seatStatus(eventID); st[seats[0]] != "available" {
		t.Fatalf("seat = %s", st[seats[0]])
	}
	cmds := e.commands(order.ID)
	last := cmds[len(cmds)-1]
	if last.Type != typeRefund || last.Payload["reason"] != "payment_timeout" || last.Payload["order_id"] != order.ID {
		t.Fatalf("last command = %+v", last)
	}
	if s := e.saga(order.ID); s.State != "compensating" || s.Attempts != 1 {
		t.Fatalf("saga = %+v", s)
	}

	// The refund is re-sent until payment answers, with growing spacing.
	e.timeouts(sagaCfg.StepTimeout)
	if got := commandTypes(e.commands(order.ID)); got[len(got)-1] != typeRefund || len(got) != 5 {
		t.Fatalf("outbox = %v", got)
	}
	if s := e.saga(order.ID); s.Attempts != 2 || !s.Deadline.Equal(e.clock.Now().Add(2*sagaCfg.StepTimeout)) {
		t.Fatalf("saga = %+v", s)
	}

	// The charge went through late: the refund (already requested) takes care of it.
	e.pay(order.ID, app.OutcomeSucceeded, "")
	if o := e.order(alice, order.ID); o.Status != "failed" {
		t.Fatalf("a late success must not resurrect a compensated order: %s", o.Status)
	}
	e.pay(order.ID, app.OutcomeRefunded, "")
	if s := e.saga(order.ID); s.State != "compensated" {
		t.Fatalf("saga = %s", s.State)
	}
	e.timeouts(time.Hour)
	if n := len(e.commands(order.ID)); n != 5 {
		t.Fatalf("a compensated saga must stop sending commands, outbox has %d", n)
	}
}

func TestTimeoutAsksPaymentBeforeRetrying(t *testing.T) {
	tests := []struct {
		name       string
		payment    *app.PaymentResult
		wantOrder  string
		wantSaga   string
		wantOutbox int
	}{
		{"payment succeeded but its event is late", &app.PaymentResult{PaymentID: "p1", Status: app.PaymentSucceeded}, "confirmed", "completed", 1},
		{"payment failed but its event is late", &app.PaymentResult{PaymentID: "p1", Status: app.PaymentFailed, FailureReason: "insufficient_funds"}, "failed", "aborted", 1},
		{"payment still pending", &app.PaymentResult{PaymentID: "p1", Status: app.PaymentPending}, "confirming", "awaiting_payment", 2},
		{"payment never saw the order", nil, "confirming", "awaiting_payment", 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			alice, _, _, order := checkout(t, e, 1)
			if tc.payment != nil {
				e.payments.set(order.ID, *tc.payment)
			}
			e.timeouts(sagaCfg.StepTimeout)
			if o := e.order(alice, order.ID); o.Status != tc.wantOrder {
				t.Fatalf("order = %s, want %s", o.Status, tc.wantOrder)
			}
			if s := e.saga(order.ID); s.State != tc.wantSaga {
				t.Fatalf("saga = %s, want %s", s.State, tc.wantSaga)
			}
			if n := len(e.commands(order.ID)); n != tc.wantOutbox {
				t.Fatalf("outbox has %d messages, want %d", n, tc.wantOutbox)
			}
		})
	}

	t.Run("payment service unreachable: re-send anyway", func(t *testing.T) {
		e := newEnv(t)
		_, _, _, order := checkout(t, e, 1)
		e.payments.failWith = app.ErrPaymentUnavailable
		e.timeouts(sagaCfg.StepTimeout)
		if s := e.saga(order.ID); s.Attempts != 2 {
			t.Fatalf("saga = %+v", s)
		}
	})
}

func TestPaidButSeatsLostIsRefunded(t *testing.T) {
	e := newEnv(t)
	alice, eventID, seats, order := checkout(t, e, 1)

	// The worker was down for longer than the hold: the seat was reclaimed by someone else.
	e.clock.Advance(10*time.Minute + time.Second)
	bob := e.user("bob@example.com")
	bobs := e.placeOrder(bob, "b1", eventID, seats[0])

	// Then the payment succeeds: the order cannot be confirmed — refund.
	e.pay(order.ID, app.OutcomeSucceeded, "")
	o := e.order(alice, order.ID)
	if o.Status != "failed" || o.FailureReason != "seats_lost" {
		t.Fatalf("order = %+v", o)
	}
	if got := commandTypes(e.commands(order.ID)); got[len(got)-1] != typeRefund {
		t.Fatalf("outbox = %v", got)
	}
	// Bob's hold is untouched.
	var owner string
	if err := testDB.Pool.QueryRow(t.Context(), `SELECT order_id::text FROM seats WHERE id = $1`, seats[0]).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != bobs.ID {
		t.Fatalf("seat owner = %s, want bob's order %s", owner, bobs.ID)
	}
}

func TestPaymentEventForUnknownOrderIsIgnored(t *testing.T) {
	e := newEnv(t)
	e.deliver(app.PaymentEvent{MessageID: "m1", OrderID: uuid.New(), Outcome: app.OutcomeSucceeded})
}

func TestMalformedPaymentEventIsPermanent(t *testing.T) {
	_, ok, err := messaging.DecodePaymentEvent(kafkax.Message{ID: "m1", Type: "payment.v1.PaymentSucceeded", Payload: []byte("{not json")})
	if ok || !kafkax.IsPermanent(err) {
		t.Fatalf("decode = %v, %v; want a permanent error", ok, err)
	}
	_, ok, err = messaging.DecodePaymentEvent(kafkax.Message{ID: "m2", Type: "payment.v1.PaymentSucceeded", Payload: []byte(`{"order_id":"nope"}`)})
	if ok || !kafkax.IsPermanent(err) {
		t.Fatalf("invalid order id: %v, %v", ok, err)
	}
	_, ok, err = messaging.DecodePaymentEvent(kafkax.Message{ID: "m3", Type: "payment.v1.SomethingNew", Payload: []byte(`{}`)})
	if ok || err != nil {
		t.Fatalf("unknown types are skipped, not failed: %v, %v", ok, err)
	}
}
