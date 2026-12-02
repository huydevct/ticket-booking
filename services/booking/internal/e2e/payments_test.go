package e2e_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
)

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

func TestConfirmChargesThroughPaymentService(t *testing.T) {
	e := newEnv(t)
	eventID, seats := e.publishedEvent(e.admin(), 2)
	alice := e.user("alice@example.com")
	order := e.placeOrder(alice, "a1", eventID, seats[0], seats[1])

	r := e.confirm(alice, order.ID, header("X-Request-ID", "req-confirm-1"))
	expectStatus(t, r, http.StatusOK)
	var confirmed orderBody
	r.json(t, &confirmed)
	if confirmed.Status != "confirmed" {
		t.Fatalf("status = %s", confirmed.Status)
	}
	if st := e.seatStatus(eventID); st[seats[0]] != "sold" || st[seats[1]] != "sold" {
		t.Fatalf("seats = %v", st)
	}

	charges, _, deadlines, requestIDs := e.payments.snapshot()
	if len(charges) != 1 {
		t.Fatalf("charges = %d, want 1", len(charges))
	}
	c := charges[0]
	if c.GetOrderId() != order.ID || c.GetAmount().GetAmount() != order.TotalAmount || c.GetAmount().GetCurrency() != "VND" {
		t.Fatalf("charge request = %v, order = %+v", c, order)
	}
	// The user's request ID and a deadline travel with the gRPC call.
	if requestIDs[0] != "req-confirm-1" {
		t.Errorf("request id at payment = %q, want req-confirm-1", requestIDs[0])
	}
	if len(deadlines) != 1 || deadlines[0] <= 0 || deadlines[0] > paymentTimeout {
		t.Errorf("deadline at payment = %v, want within (0, %v]", deadlines, paymentTimeout)
	}

	// Confirming again is idempotent and does not charge again.
	r = e.confirm(alice, order.ID)
	expectStatus(t, r, http.StatusOK)
	if charges, _, _, _ := e.payments.snapshot(); len(charges) != 1 {
		t.Fatalf("second confirm charged again: %d charges", len(charges))
	}
}

func TestConfirmDeclined(t *testing.T) {
	e := newEnv(t)
	eventID, seats := e.publishedEvent(e.admin(), 1)
	alice := e.user("alice@example.com")
	order := e.placeOrder(alice, "a1", eventID, seats[0])
	e.payments.setOnCharge(func(_ context.Context, req *paymentv1.ChargeRequest, _ int) (*paymentv1.Payment, error) {
		return e.payments.payment(req, paymentv1.PaymentStatus_PAYMENT_STATUS_FAILED, "insufficient_funds"), nil
	})

	r := e.confirm(alice, order.ID)
	expectStatus(t, r, http.StatusPaymentRequired)
	if d, _ := r.problem(t)["detail"].(string); d != "the payment was declined: insufficient_funds" {
		t.Errorf("detail = %q", d)
	}
	// The order and its hold are untouched; the user can still cancel.
	if st := e.seatStatus(eventID); st[seats[0]] != "held" {
		t.Fatalf("seat = %s, want held", st[seats[0]])
	}
	expectStatus(t, e.do(http.MethodPost, "/v1/orders/"+order.ID+"/cancel", nil, bearer(alice)), http.StatusOK)
}

func TestConfirmWhenPaymentUnavailable(t *testing.T) {
	t.Run("app-level unavailable with pushback is not retried by the client", func(t *testing.T) {
		e := newEnv(t)
		eventID, seats := e.publishedEvent(e.admin(), 1)
		alice := e.user("alice@example.com")
		order := e.placeOrder(alice, "a1", eventID, seats[0])
		e.payments.setOnCharge(func(ctx context.Context, req *paymentv1.ChargeRequest, call int) (*paymentv1.Payment, error) {
			if call == 1 {
				_ = grpc.SetTrailer(ctx, map[string][]string{"grpc-retry-pushback-ms": {"-1"}})
				return nil, status.Error(codes.Unavailable, "bank unavailable")
			}
			return e.payments.payment(req, paymentv1.PaymentStatus_PAYMENT_STATUS_SUCCEEDED, ""), nil
		})

		r := e.confirm(alice, order.ID)
		expectStatus(t, r, http.StatusServiceUnavailable)
		if r.header.Get("Retry-After") == "" {
			t.Error("503 without Retry-After")
		}
		if charges, _, _, _ := e.payments.snapshot(); len(charges) != 1 {
			t.Fatalf("charges = %d, want 1: pushback must stop gRPC's automatic retry", len(charges))
		}
		// The order is still pending; trying again (same idempotent charge) succeeds.
		expectStatus(t, e.confirm(alice, order.ID), http.StatusOK)
	})

	t.Run("transport-level unavailable is retried transparently", func(t *testing.T) {
		e := newEnv(t)
		eventID, seats := e.publishedEvent(e.admin(), 1)
		alice := e.user("alice@example.com")
		order := e.placeOrder(alice, "a1", eventID, seats[0])
		e.payments.setOnCharge(func(_ context.Context, req *paymentv1.ChargeRequest, call int) (*paymentv1.Payment, error) {
			if call == 1 {
				return nil, status.Error(codes.Unavailable, "connection reset") // no pushback
			}
			return e.payments.payment(req, paymentv1.PaymentStatus_PAYMENT_STATUS_SUCCEEDED, ""), nil
		})
		expectStatus(t, e.confirm(alice, order.ID), http.StatusOK)
		if charges, _, _, _ := e.payments.snapshot(); len(charges) != 2 {
			t.Fatalf("charges = %d, want 2 (one automatic retry)", len(charges))
		}
	})

	t.Run("slow payment service hits the deadline", func(t *testing.T) {
		e := newEnv(t)
		eventID, seats := e.publishedEvent(e.admin(), 1)
		alice := e.user("alice@example.com")
		order := e.placeOrder(alice, "a1", eventID, seats[0])
		cancelled := make(chan bool, 1)
		e.payments.setOnCharge(func(ctx context.Context, _ *paymentv1.ChargeRequest, _ int) (*paymentv1.Payment, error) {
			select {
			case <-ctx.Done(): // the propagated deadline cancels the server-side work too
				cancelled <- true
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
				cancelled <- false
				return nil, status.Error(codes.Internal, "should not get here")
			}
		})
		start := time.Now()
		expectStatus(t, e.confirm(alice, order.ID), http.StatusServiceUnavailable)
		if elapsed := time.Since(start); elapsed > 2*paymentTimeout {
			t.Fatalf("confirm took %v with a %v payment timeout", elapsed, paymentTimeout)
		}
		if !<-cancelled {
			t.Fatal("the payment service did not see its context cancelled")
		}
	})
}

func TestConfirmRefundsWhenOrderExpiredDuringPayment(t *testing.T) {
	e := newEnv(t)
	eventID, seats := e.publishedEvent(e.admin(), 1)
	alice := e.user("alice@example.com")
	order := e.placeOrder(alice, "a1", eventID, seats[0])

	// The charge succeeds, but meanwhile the hold runs out.
	e.payments.setOnCharge(func(_ context.Context, req *paymentv1.ChargeRequest, _ int) (*paymentv1.Payment, error) {
		e.clock.Advance(10 * time.Minute)
		return e.payments.payment(req, paymentv1.PaymentStatus_PAYMENT_STATUS_SUCCEEDED, ""), nil
	})
	r := e.confirm(alice, order.ID)
	expectStatus(t, r, http.StatusConflict)
	if _, refunds, _, _ := e.payments.snapshot(); len(refunds) != 1 || refunds[0] != order.ID {
		t.Fatalf("refunds = %v, want the order refunded", refunds)
	}
}

func TestConfirmRefusesWhenHoldAlmostExpired(t *testing.T) {
	e := newEnv(t)
	eventID, seats := e.publishedEvent(e.admin(), 1)
	alice := e.user("alice@example.com")
	order := e.placeOrder(alice, "a1", eventID, seats[0])

	e.clock.Advance(10*time.Minute - 10*time.Second) // less than PAYMENT_MIN_HOLD_LEFT (30s) left
	expectStatus(t, e.confirm(alice, order.ID), http.StatusConflict)
	if charges, _, _, _ := e.payments.snapshot(); len(charges) != 0 {
		t.Fatal("a payment was started although the hold was about to expire")
	}
}
