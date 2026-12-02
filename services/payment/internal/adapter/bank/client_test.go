package bank_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/bank"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
	"github.com/huydevct/ticket-booking/services/payment/internal/mockbank"
	"github.com/huydevct/ticket-booking/services/payment/internal/resilience"
)

var discard = slog.New(slog.DiscardHandler)

type env struct {
	bank     *mockbank.Bank
	client   *bank.Client
	requests atomic.Int64 // HTTP requests that reached the bank
}

func newEnv(t *testing.T, faults mockbank.Faults, rand func() float64, cfg bank.Config) *env {
	t.Helper()
	e := &env{}
	var err error
	e.bank, err = mockbank.New(faults, discard, mockbank.WithRand(rand))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.requests.Add(1)
		e.bank.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	cfg.BaseURL = srv.URL
	if cfg.AttemptTimeout == 0 {
		cfg.AttemptTimeout = 200 * time.Millisecond
	}
	if cfg.Retry.MaxAttempts == 0 {
		cfg.Retry = resilience.Policy{MaxAttempts: 4, InitialBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}
	}
	if cfg.Breaker.FailureThreshold == 0 {
		cfg.Breaker = resilience.BreakerConfig{FailureThreshold: 100, OpenTimeout: time.Minute}
	}
	e.client, err = bank.New(cfg, prometheus.NewRegistry(), discard)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func money(t *testing.T, amount int64) domain.Money {
	t.Helper()
	m, err := domain.NewMoney(amount, "VND")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestChargeRetriesFailureBeforeProcessing(t *testing.T) {
	e := newEnv(t, mockbank.TestFaults(), mockbank.Script(mockbank.RollFailBefore, mockbank.RollFailBefore), bank.Config{})
	ch, err := e.client.Charge(context.Background(), "key-1", money(t, 100_000))
	if err != nil {
		t.Fatal(err)
	}
	if ch.Status != app.BankSucceeded || ch.Key != "key-1" || ch.Amount.Amount != 100_000 {
		t.Fatalf("charge = %+v", ch)
	}
	if n := e.requests.Load(); n != 3 {
		t.Fatalf("requests = %d, want 3 (2 failures + 1 success)", n)
	}
}

// The scenario idempotency keys exist for: the bank charged, but the answer was lost.
func TestAmbiguousFailuresDoNotDoubleCharge(t *testing.T) {
	tests := map[string]float64{
		"500 after processing":  mockbank.RollFailAfter,
		"hang after processing": mockbank.RollHang,
	}
	for name, roll := range tests {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, mockbank.TestFaults(), mockbank.Script(roll), bank.Config{AttemptTimeout: 100 * time.Millisecond})
			ch, err := e.client.Charge(context.Background(), "key-ambiguous", money(t, 100_000))
			if err != nil {
				t.Fatal(err)
			}
			charges := e.bank.Charges()
			if len(charges) != 1 {
				t.Fatalf("bank has %d charges, want exactly 1", len(charges))
			}
			if ch.ID != charges[0].ID {
				t.Fatalf("retry returned charge %s, bank has %s", ch.ID, charges[0].ID)
			}
			if n := e.requests.Load(); n != 2 {
				t.Fatalf("requests = %d, want 2", n)
			}
		})
	}
}

func TestDeclineIsAResultNotARetry(t *testing.T) {
	e := newEnv(t, mockbank.TestFaults(), mockbank.Script(), bank.Config{})
	ch, err := e.client.Charge(context.Background(), "key-big", money(t, 60_000_000))
	if err != nil {
		t.Fatal(err)
	}
	if ch.Status != app.BankDeclined || ch.DeclineCode != "insufficient_funds" {
		t.Fatalf("charge = %+v, want declined", ch)
	}
	if n := e.requests.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}

func TestClientErrorsAreNotRetried(t *testing.T) {
	e := newEnv(t, mockbank.TestFaults(), mockbank.Script(), bank.Config{})
	if _, err := e.client.Charge(context.Background(), "key-reuse", money(t, 100)); err != nil {
		t.Fatal(err)
	}
	// Same key, different amount: the bank answers 422 — a bug on our side, never retried.
	_, err := e.client.Charge(context.Background(), "key-reuse", money(t, 200))
	if err == nil || errors.Is(err, app.ErrBankUnavailable) {
		t.Fatalf("err = %v, want a non-retryable client error", err)
	}
	if n := e.requests.Load(); n != 2 {
		t.Fatalf("requests = %d, want 2", n)
	}
}

func TestGetRefundAndList(t *testing.T) {
	e := newEnv(t, mockbank.TestFaults(), mockbank.Script(), bank.Config{})
	ctx := context.Background()

	if _, err := e.client.GetCharge(ctx, "nope"); !errors.Is(err, app.ErrBankChargeNotFound) {
		t.Fatalf("GetCharge(nope) err = %v, want ErrBankChargeNotFound", err)
	}
	if _, err := e.client.Refund(ctx, "nope"); !errors.Is(err, app.ErrBankChargeNotFound) {
		t.Fatalf("Refund(nope) err = %v, want ErrBankChargeNotFound", err)
	}

	before := time.Now().Add(-time.Second)
	if _, err := e.client.Charge(ctx, "k1", money(t, 100)); err != nil {
		t.Fatal(err)
	}
	refunded, err := e.client.Refund(ctx, "k1")
	if err != nil || refunded.Status != app.BankRefunded {
		t.Fatalf("Refund = %+v, %v", refunded, err)
	}
	again, err := e.client.Refund(ctx, "k1")
	if err != nil || again.Status != app.BankRefunded {
		t.Fatalf("second Refund = %+v, %v", again, err)
	}
	got, err := e.client.GetCharge(ctx, "k1")
	if err != nil || got.Status != app.BankRefunded {
		t.Fatalf("GetCharge = %+v, %v", got, err)
	}
	list, err := e.client.ListCharges(ctx, before)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListCharges = %+v, %v", list, err)
	}
	if list, _ := e.client.ListCharges(ctx, time.Now().Add(time.Hour)); len(list) != 0 {
		t.Fatalf("ListCharges(future) = %d charges", len(list))
	}
}

func TestBreakerOpensAndFailsFast(t *testing.T) {
	faults := mockbank.TestFaults()
	faults.FailBeforeRate, faults.FailAfterRate, faults.HangRate = 1, 0, 0 // the bank is down
	e := newEnv(t, faults, nil, bank.Config{
		Retry:   resilience.Policy{MaxAttempts: 2, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond},
		Breaker: resilience.BreakerConfig{FailureThreshold: 3, OpenTimeout: time.Minute},
	})
	ctx := context.Background()

	for i := range 2 { // 2 calls × 2 attempts = 4 failures ≥ threshold 3
		if _, err := e.client.Charge(ctx, "k", money(t, 100)); !errors.Is(err, app.ErrBankUnavailable) {
			t.Fatalf("call %d: err = %v, want ErrBankUnavailable", i, err)
		}
	}
	if e.client.BreakerState() != resilience.Open {
		t.Fatalf("breaker = %v, want open", e.client.BreakerState())
	}
	sent := e.requests.Load()
	start := time.Now()
	_, err := e.client.Charge(ctx, "k", money(t, 100))
	if !errors.Is(err, app.ErrBankUnavailable) || !errors.Is(err, resilience.ErrOpen) {
		t.Fatalf("err = %v, want ErrBankUnavailable wrapping ErrOpen", err)
	}
	if e.requests.Load() != sent {
		t.Fatal("an open breaker still sent a request to the bank")
	}
	if time.Since(start) > 20*time.Millisecond {
		t.Fatalf("open breaker took %v to fail", time.Since(start))
	}
}

func TestCallerDeadlineStopsRetries(t *testing.T) {
	faults := mockbank.TestFaults()
	faults.FailBeforeRate, faults.FailAfterRate, faults.HangRate = 0, 0, 1 // the bank never answers
	e := newEnv(t, faults, nil, bank.Config{
		AttemptTimeout: time.Second,
		Retry:          resilience.Policy{MaxAttempts: 10, InitialBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond},
		Breaker:        resilience.BreakerConfig{FailureThreshold: 1, OpenTimeout: time.Minute},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := e.client.Charge(ctx, "k", money(t, 100))
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 450*time.Millisecond {
		t.Fatalf("Charge returned after %v; the caller's 300ms deadline was not honoured", elapsed)
	}
	// Our own deadline says nothing about the bank's health: the breaker must stay closed.
	if e.client.BreakerState() != resilience.Closed {
		t.Fatalf("breaker = %v, want closed", e.client.BreakerState())
	}
}
