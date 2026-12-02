package e2e

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/grpcapi"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/mockbank"
)

const (
	pending   = paymentv1.PaymentStatus_PAYMENT_STATUS_PENDING
	succeeded = paymentv1.PaymentStatus_PAYMENT_STATUS_SUCCEEDED
	failed    = paymentv1.PaymentStatus_PAYMENT_STATUS_FAILED
	refunded  = paymentv1.PaymentStatus_PAYMENT_STATUS_REFUNDED
)

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("code = %v (%v), want %v", got, err, want)
	}
}

func TestChargeAndReplay(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
	ctx := context.Background()
	req := e.chargeReq(1_500_000)

	resp, err := e.client.Charge(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	p := resp.GetPayment()
	if p.GetStatus() != succeeded || p.GetOrderId() != req.GetOrderId() || p.GetAmount().GetAmount() != 1_500_000 {
		t.Fatalf("payment = %v", p)
	}
	wantLedger := []string{"charge:bank_clearing:1500000", "charge:ticket_sales:-1500000"}
	if got := e.ledger(p.GetId()); !slices.Equal(got, wantLedger) {
		t.Fatalf("ledger = %v, want %v", got, wantLedger)
	}

	// Replays never reach the bank again.
	for range 3 {
		again, err := e.client.Charge(ctx, req)
		if err != nil || again.GetPayment().GetId() != p.GetId() || again.GetPayment().GetStatus() != succeeded {
			t.Fatalf("replay = %v, %v", again, err)
		}
	}
	if n := len(e.bank.Charges()); n != 1 {
		t.Fatalf("bank charges = %d, want 1", n)
	}
	got, err := e.client.GetPayment(ctx, &paymentv1.GetPaymentRequest{OrderId: req.GetOrderId()})
	if err != nil || got.GetPayment().GetId() != p.GetId() {
		t.Fatalf("GetPayment = %v, %v", got, err)
	}
	if b := e.balances(); b["bank_clearing"] != 1_500_000 || b["ticket_sales"] != -1_500_000 {
		t.Fatalf("balances = %v", b)
	}
}

func TestChargeDeclined(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
	ctx := context.Background()
	req := e.chargeReq(60_000_000) // above the mock bank's decline limit

	resp, err := e.client.Charge(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if p := resp.GetPayment(); p.GetStatus() != failed || p.GetFailureReason() != "insufficient_funds" {
		t.Fatalf("payment = %v, want failed/insufficient_funds", p)
	}
	if got := e.ledger(resp.GetPayment().GetId()); len(got) != 0 {
		t.Fatalf("a declined payment was booked: %v", got)
	}
	again, err := e.client.Charge(ctx, req)
	if err != nil || again.GetPayment().GetStatus() != failed {
		t.Fatalf("replay = %v, %v", again, err)
	}
	_, err = e.client.Refund(ctx, &paymentv1.RefundRequest{OrderId: req.GetOrderId()})
	wantCode(t, err, codes.FailedPrecondition)
}

func TestChargeValidationAndConflicts(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
	ctx := context.Background()

	_, err := e.client.Charge(ctx, &paymentv1.ChargeRequest{OrderId: "nope", CustomerId: uuid.NewString(), Amount: vnd(1)})
	wantCode(t, err, codes.InvalidArgument)
	_, err = e.client.Charge(ctx, &paymentv1.ChargeRequest{OrderId: uuid.NewString(), CustomerId: uuid.NewString(), Amount: vnd(0)})
	wantCode(t, err, codes.InvalidArgument)
	_, err = e.client.Charge(ctx, &paymentv1.ChargeRequest{
		OrderId: uuid.NewString(), CustomerId: uuid.NewString(), Amount: &paymentv1.Money{Amount: 1, Currency: "dong"},
	})
	wantCode(t, err, codes.InvalidArgument)

	req := e.chargeReq(1000)
	if _, err := e.client.Charge(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.Amount = vnd(2000) // same order, different amount
	_, err = e.client.Charge(ctx, req)
	wantCode(t, err, codes.FailedPrecondition)

	_, err = e.client.GetPayment(ctx, &paymentv1.GetPaymentRequest{OrderId: uuid.NewString()})
	wantCode(t, err, codes.NotFound)
	_, err = e.client.Refund(ctx, &paymentv1.RefundRequest{OrderId: uuid.NewString()})
	wantCode(t, err, codes.NotFound)
}

func TestRefund(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
	ctx := context.Background()
	req := e.chargeReq(700_000)
	charged, err := e.client.Charge(ctx, req)
	if err != nil {
		t.Fatal(err)
	}

	for range 2 { // refunding twice is a no-op
		resp, err := e.client.Refund(ctx, &paymentv1.RefundRequest{OrderId: req.GetOrderId()})
		if err != nil || resp.GetPayment().GetStatus() != refunded {
			t.Fatalf("Refund = %v, %v", resp, err)
		}
	}
	want := []string{
		"charge:bank_clearing:700000", "charge:ticket_sales:-700000",
		"refund:ticket_sales:700000", "refund:bank_clearing:-700000",
	}
	if got := e.ledger(charged.GetPayment().GetId()); !slices.Equal(got, want) {
		t.Fatalf("ledger = %v, want %v", got, want)
	}
	if b := e.balances(); b["bank_clearing"] != 0 || b["ticket_sales"] != 0 {
		t.Fatalf("balances after refund = %v, want all zero", b)
	}
}

func TestConcurrentChargesOfOneOrder(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.Faults{LatencyMin: mockbank.Duration(20 * time.Millisecond), LatencyMax: mockbank.Duration(50 * time.Millisecond)}})
	ctx := context.Background()
	req := e.chargeReq(250_000)

	var wg sync.WaitGroup
	ids := make(chan string, 20)
	for range 20 {
		wg.Go(func() {
			resp, err := e.client.Charge(ctx, req)
			if err != nil {
				t.Error(err)
				return
			}
			ids <- resp.GetPayment().GetId()
		})
	}
	wg.Wait()
	close(ids)
	var first string
	for id := range ids {
		if first == "" {
			first = id
		}
		if id != first {
			t.Fatalf("two payments for one order: %s and %s", first, id)
		}
	}
	if n := len(e.bank.Charges()); n != 1 {
		t.Fatalf("bank charges = %d, want 1", n)
	}
	if got := e.ledger(first); len(got) != 2 {
		t.Fatalf("ledger = %v, want exactly one charge posting", got)
	}
}

// "Xong khi" of the roadmap: the bank charges but never answers. The caller times out, the payment
// stays pending, and both a retry and the reconciliation job settle it — without charging twice.
func TestBankTimeout(t *testing.T) {
	hang := mockbank.TestFaults()
	hang.FailBeforeRate, hang.FailAfterRate, hang.HangRate = 0, 0, 1

	t.Run("reconciliation settles the pending payment", func(t *testing.T) {
		e := newEnv(t, options{faults: hang, attemptTimeout: 200 * time.Millisecond, maxAttempts: 2})
		req := e.chargeReq(990_000)

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := e.client.Charge(ctx, req)
		if c := status.Code(err); c != codes.Unavailable && c != codes.DeadlineExceeded {
			t.Fatalf("code = %v (%v), want Unavailable or DeadlineExceeded", c, err)
		}
		p, err := e.client.GetPayment(context.Background(), &paymentv1.GetPaymentRequest{OrderId: req.GetOrderId()})
		if err != nil || p.GetPayment().GetStatus() != pending {
			t.Fatalf("after timeout: %v, %v; want pending", p, err)
		}
		if n := e.bankChargesFor(p.GetPayment().GetId()); n != 1 {
			t.Fatalf("the bank has %d charges, want 1 (money moved although we got no answer)", n)
		}

		// The bank is the source of truth: reconciliation finds the charge and settles the payment.
		rep, err := e.reconciler.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep.Counts[app.FindingResolved] != 1 || rep.NeedsAttention() {
			t.Fatalf("report = %+v", rep)
		}
		// A second run finds nothing left to do (idempotent).
		if rep, err := e.reconciler.Run(context.Background()); err != nil || len(rep.Findings) != 0 {
			t.Fatalf("second run = %+v, %v", rep, err)
		}
		after, _ := e.client.GetPayment(context.Background(), &paymentv1.GetPaymentRequest{OrderId: req.GetOrderId()})
		if after.GetPayment().GetStatus() != succeeded {
			t.Fatalf("after reconciliation: %v", after)
		}
		if got := e.ledger(after.GetPayment().GetId()); len(got) != 2 {
			t.Fatalf("ledger = %v", got)
		}
	})

	t.Run("retrying the same charge settles it without charging twice", func(t *testing.T) {
		e := newEnv(t, options{faults: hang, attemptTimeout: 200 * time.Millisecond, maxAttempts: 2})
		req := e.chargeReq(990_000)

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := e.client.Charge(ctx, req); err == nil {
			t.Fatal("charge against a hanging bank succeeded")
		}
		if err := e.bank.SetFaults(mockbank.Faults{}); err != nil { // the bank recovers
			t.Fatal(err)
		}
		resp, err := e.client.Charge(context.Background(), req)
		if err != nil || resp.GetPayment().GetStatus() != succeeded {
			t.Fatalf("retry = %v, %v", resp, err)
		}
		if n := len(e.bank.Charges()); n != 1 {
			t.Fatalf("bank charges = %d, want 1", n)
		}
	})
}

// The caller's deadline travels with the gRPC call (grpc-timeout header) down to the bank request.
func TestDeadlinePropagation(t *testing.T) {
	slow := mockbank.Faults{LatencyMin: mockbank.Duration(2 * time.Second), LatencyMax: mockbank.Duration(2 * time.Second)}
	e := newEnv(t, options{faults: slow, attemptTimeout: 5 * time.Second})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := e.client.Charge(ctx, e.chargeReq(1000))
	wantCode(t, err, codes.DeadlineExceeded)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Charge took %v with a 300ms deadline", elapsed)
	}
	// The payment service cancelled its bank request when the deadline passed, so the bank — still
	// in its 2s latency — never processed it.
	time.Sleep(2500 * time.Millisecond)
	if n := len(e.bank.Charges()); n != 0 {
		t.Fatalf("bank processed %d charges after the caller's deadline", n)
	}
}

func TestBankDownOpensBreakerWithPushback(t *testing.T) {
	down := mockbank.TestFaults()
	down.FailBeforeRate, down.FailAfterRate, down.HangRate = 1, 0, 0
	e := newEnv(t, options{faults: down, maxAttempts: 2, breakerThresh: 3})
	ctx := context.Background()

	for i := range 2 {
		var trailer metadata.MD
		_, err := e.client.Charge(ctx, e.chargeReq(1000), grpc.Trailer(&trailer))
		wantCode(t, err, codes.Unavailable)
		if got := trailer.Get(grpcapi.PushbackHeader); len(got) != 1 || got[0] != "-1" {
			t.Fatalf("call %d: pushback trailer = %v, want [-1] so clients do not retry on top of our retries", i, got)
		}
	}
	// The breaker is open now: the next call fails fast without touching the bank.
	start := time.Now()
	_, err := e.client.Charge(ctx, e.chargeReq(1000))
	wantCode(t, err, codes.Unavailable)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("open breaker took %v", elapsed)
	}
}

func TestServiceAuthentication(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})
	ctx := context.Background()

	anonymous := paymentv1.NewPaymentServiceClient(e.dialAnonymous())
	_, err := anonymous.Charge(ctx, e.chargeReq(1000))
	wantCode(t, err, codes.Unauthenticated)

	wrongSecret := paymentv1.NewPaymentServiceClient(e.dial("booking", "a-different-secret-that-is-long-enough-123"))
	_, err = wrongSecret.Charge(ctx, e.chargeReq(1000))
	wantCode(t, err, codes.Unauthenticated)

	notAllowed := paymentv1.NewPaymentServiceClient(e.dial("realtime", testSecret))
	_, err = notAllowed.Charge(ctx, e.chargeReq(1000))
	wantCode(t, err, codes.PermissionDenied)

	// Health checks need no token (kubelet / load balancers call them).
	h, err := healthpb.NewHealthClient(e.dialAnonymous()).Check(ctx, &healthpb.HealthCheckRequest{Service: "payment.v1.PaymentService"})
	if err != nil || h.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health = %v, %v", h, err)
	}
}

// Random bank failures, concurrent charges and refunds: whatever happens, balances recomputed from
// the ledger match the payments, the ledger sums to zero, and the bank and we agree.
func TestLedgerStaysConsistentUnderChaos(t *testing.T) {
	chaos := mockbank.Faults{
		LatencyMax: mockbank.Duration(20 * time.Millisecond), FailBeforeRate: 0.1, FailAfterRate: 0.05, HangRate: 0.05,
		HangDuration: mockbank.Duration(time.Second), DeclineAbove: 9_000_000,
	}
	e := newEnv(t, options{faults: chaos, attemptTimeout: 100 * time.Millisecond, maxAttempts: 3})

	const orders = 60
	var wg sync.WaitGroup
	for i := range orders {
		wg.Go(func() {
			req := e.chargeReq(int64(1_000 + rand.IntN(10_000_000)))
			var resp *paymentv1.ChargeResponse
			var err error
			for range 5 { // a caller that retries an unknown outcome a few times, then gives up
				ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
				resp, err = e.client.Charge(ctx, req)
				cancel()
				if err == nil {
					break
				}
			}
			if err == nil && resp.GetPayment().GetStatus() == succeeded && i%3 == 0 {
				ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
				_, _ = e.client.Refund(ctx, &paymentv1.RefundRequest{OrderId: req.GetOrderId()})
				cancel()
			}
		})
	}
	wg.Wait()

	// Let the bank behave, wait past the grace period, and reconcile.
	if err := e.bank.SetFaults(mockbank.Faults{DeclineAbove: 9_000_000}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // hanging requests finish
	e.clock.Advance(time.Minute)
	rep, err := e.reconciler.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.NeedsAttention() {
		t.Fatalf("reconciliation needs attention: %+v", rep.Findings)
	}
	t.Logf("reconciliation counts: %v", rep.Counts)

	// Independent check against the bank: what it holds for us must equal bank_clearing.
	var atBank int64
	for _, c := range e.bank.Charges() {
		if c.Status == mockbank.StatusSucceeded {
			atBank += c.Amount
		}
	}
	b := e.balances()
	if b["bank_clearing"] != atBank {
		t.Fatalf("bank_clearing = %d, bank holds %d", b["bank_clearing"], atBank)
	}
	if b["bank_clearing"]+b["ticket_sales"] != 0 {
		t.Fatalf("ledger does not sum to zero: %v", b)
	}
	var unbalanced int
	if err := testDB.Pool.QueryRow(context.Background(), `
		SELECT count(*) FROM (SELECT transaction_id FROM ledger_entries GROUP BY transaction_id HAVING sum(amount) <> 0) x`,
	).Scan(&unbalanced); err != nil || unbalanced != 0 {
		t.Fatalf("unbalanced transactions = %d, %v", unbalanced, err)
	}
}

func TestReconciliationHealsAndReports(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.Faults{}})
	ctx := context.Background()

	// A payment created while the bank was down (every attempt rejected before processing)...
	if err := e.bank.SetFaults(mockbank.Faults{FailBeforeRate: 1}); err != nil {
		t.Fatal(err)
	}
	req := e.chargeReq(5_000)
	_, err := e.client.Charge(ctx, req)
	wantCode(t, err, codes.Unavailable)
	if err := e.bank.SetFaults(mockbank.Faults{}); err != nil {
		t.Fatal(err)
	}
	p, _ := e.client.GetPayment(ctx, &paymentv1.GetPaymentRequest{OrderId: req.GetOrderId()})

	// ...is abandoned after an hour unknown to the bank.
	e.clock.Advance(2 * time.Hour)
	rep, err := e.reconciler.Run(ctx)
	if err != nil || rep.Counts[app.FindingAbandoned] != 1 {
		t.Fatalf("report = %+v, %v; want 1 abandoned", rep, err)
	}
	after, _ := e.client.GetPayment(ctx, &paymentv1.GetPaymentRequest{OrderId: req.GetOrderId()})
	if after.GetPayment().GetStatus() != failed || after.GetPayment().GetFailureReason() != "abandoned" {
		t.Fatalf("payment = %v", after.GetPayment())
	}

	// Then the bank turns out to have charged it after all (a very late request) — the bank wins.
	lateCharge(t, e, p.GetPayment().GetId(), 5_000)
	// And the bank has a charge we know nothing about.
	lateCharge(t, e, uuid.NewString(), 42)

	rep, err = e.reconciler.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts[app.FindingHealed] != 1 || rep.Counts[app.FindingOrphanCharge] != 1 || !rep.NeedsAttention() {
		t.Fatalf("report = %+v", rep)
	}
	healed, _ := e.client.GetPayment(ctx, &paymentv1.GetPaymentRequest{OrderId: req.GetOrderId()})
	if healed.GetPayment().GetStatus() != succeeded {
		t.Fatalf("payment = %v, want succeeded (healed from the bank)", healed.GetPayment())
	}
	if b := e.balances(); b["bank_clearing"] != 5_000 {
		t.Fatalf("balances = %v", b)
	}
}
