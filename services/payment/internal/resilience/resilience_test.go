package resilience_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/services/payment/internal/resilience"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

var errTransient = errors.New("transient")

func fastPolicy(attempts int) resilience.Policy {
	return resilience.Policy{MaxAttempts: attempts, InitialBackoff: time.Millisecond, MaxBackoff: 4 * time.Millisecond}
}

func TestRetryUntilSuccess(t *testing.T) {
	calls := 0
	err := resilience.Retry(context.Background(), fastPolicy(5), func(_ context.Context, attempt int) error {
		calls++
		if attempt != calls {
			t.Errorf("attempt = %d, want %d", attempt, calls)
		}
		if calls < 3 {
			return errTransient
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

func TestRetryGivesUp(t *testing.T) {
	calls := 0
	err := resilience.Retry(context.Background(), fastPolicy(4), func(context.Context, int) error {
		calls++
		return errTransient
	})
	if !errors.Is(err, errTransient) || calls != 4 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

func TestRetryStopsOnPermanent(t *testing.T) {
	calls := 0
	errBad := errors.New("bad request")
	err := resilience.Retry(context.Background(), fastPolicy(5), func(context.Context, int) error {
		calls++
		return resilience.Permanent(errBad)
	})
	if !errors.Is(err, errBad) || !resilience.IsPermanent(err) || calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

func TestRetryRespectsDeadline(t *testing.T) {
	// Backoff of up to 1s but only 50ms left: Retry must not sleep past the deadline.
	p := resilience.Policy{MaxAttempts: 10, InitialBackoff: time.Second, MaxBackoff: time.Second, Rand: func() float64 { return 0.99 }}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	calls := 0
	err := resilience.Retry(ctx, p, func(context.Context, int) error {
		calls++
		return errTransient
	})
	if elapsed := time.Since(start); elapsed > 40*time.Millisecond {
		t.Fatalf("Retry waited %v although the next attempt could not fit before the deadline", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errTransient) || calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

func TestRetryStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := resilience.Policy{MaxAttempts: 10, InitialBackoff: time.Hour, MaxBackoff: time.Hour, Rand: func() float64 { return 0.5 }}
	go func() { time.Sleep(10 * time.Millisecond); cancel() }()
	err := resilience.Retry(ctx, p, func(context.Context, int) error { return errTransient })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestBackoffFullJitter(t *testing.T) {
	p := resilience.Policy{InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second, Multiplier: 2}

	p.Rand = func() float64 { return 0.999999 }
	wantCeil := []time.Duration{100, 200, 400, 800, 1000, 1000} // ms, capped at MaxBackoff
	for i, ceil := range wantCeil {
		got := p.Backoff(i + 1)
		if got > ceil*time.Millisecond || got < ceil*time.Millisecond*99/100 {
			t.Errorf("Backoff(%d) = %v, want just under %dms", i+1, got, ceil)
		}
	}

	p.Rand = func() float64 { return 0 }
	if got := p.Backoff(3); got != 0 {
		t.Errorf("full jitter lower bound = %v, want 0", got)
	}

	// With the real random source the waits are spread over the whole range.
	p.Rand = nil
	seen := map[time.Duration]bool{}
	for range 50 {
		d := p.Backoff(4)
		if d < 0 || d >= 800*time.Millisecond {
			t.Fatalf("Backoff(4) = %v out of [0, 800ms)", d)
		}
		seen[d] = true
	}
	if len(seen) < 40 {
		t.Errorf("only %d distinct waits out of 50: jitter is not spreading retries", len(seen))
	}
}

func TestBreakerLifecycle(t *testing.T) {
	clk := clock.NewManual(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	var transitions []string
	b := resilience.NewBreaker(resilience.BreakerConfig{
		FailureThreshold: 3, OpenTimeout: 10 * time.Second, Now: clk.Now,
		OnStateChange: func(from, to resilience.State) { transitions = append(transitions, from.String()+"→"+to.String()) },
	})

	call := func(o resilience.Outcome) error {
		done, err := b.Allow()
		if err != nil {
			return err
		}
		done(o)
		return nil
	}

	// Successes reset the consecutive-failure count.
	for _, o := range []resilience.Outcome{resilience.Failure, resilience.Failure, resilience.Success, resilience.Failure, resilience.Failure} {
		if err := call(o); err != nil {
			t.Fatal(err)
		}
	}
	if b.State() != resilience.Closed {
		t.Fatalf("state = %v after non-consecutive failures, want closed", b.State())
	}
	// Ignored outcomes neither count nor reset.
	_ = call(resilience.Ignore)
	if err := call(resilience.Failure); err != nil {
		t.Fatal(err)
	}
	if b.State() != resilience.Open {
		t.Fatalf("state = %v after 3 consecutive failures, want open", b.State())
	}
	if err := call(resilience.Success); !errors.Is(err, resilience.ErrOpen) {
		t.Fatalf("open breaker let a call through: %v", err)
	}

	clk.Advance(10 * time.Second)
	if b.State() != resilience.HalfOpen {
		t.Fatalf("state = %v after open timeout, want half-open", b.State())
	}
	probe, err := b.Allow()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Allow(); !errors.Is(err, resilience.ErrOpen) {
		t.Fatal("half-open breaker allowed a second concurrent probe")
	}
	probe(resilience.Failure)
	if b.State() != resilience.Open {
		t.Fatalf("failed probe: state = %v, want open", b.State())
	}

	clk.Advance(10 * time.Second)
	if err := call(resilience.Success); err != nil {
		t.Fatal(err)
	}
	if b.State() != resilience.Closed {
		t.Fatalf("successful probe: state = %v, want closed", b.State())
	}

	want := []string{"closed→open", "open→half-open", "half-open→open", "open→half-open", "half-open→closed"}
	if len(transitions) != len(want) {
		t.Fatalf("transitions = %v, want %v", transitions, want)
	}
	for i := range want {
		if transitions[i] != want[i] {
			t.Fatalf("transitions = %v, want %v", transitions, want)
		}
	}
}

func TestBreakerIgnoresStaleResults(t *testing.T) {
	clk := clock.NewManual(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	b := resilience.NewBreaker(resilience.BreakerConfig{FailureThreshold: 1, OpenTimeout: time.Second, Now: clk.Now})

	slow, _ := b.Allow() // a slow call started while closed
	fail, _ := b.Allow()
	fail(resilience.Failure) // opens the circuit
	clk.Advance(time.Second)
	if b.State() != resilience.HalfOpen {
		t.Fatal("want half-open")
	}
	slow(resilience.Success) // finishing now must not close the circuit without a real probe
	if b.State() != resilience.HalfOpen {
		t.Fatalf("stale success changed state to %v", b.State())
	}
}

func TestBreakerConcurrent(t *testing.T) {
	b := resilience.NewBreaker(resilience.BreakerConfig{FailureThreshold: 50, OpenTimeout: time.Hour})
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			done, err := b.Allow()
			if err != nil {
				return
			}
			allowed.Add(1)
			done(resilience.Failure)
		})
	}
	wg.Wait()
	if b.State() != resilience.Open {
		t.Fatalf("state = %v, want open", b.State())
	}
	if allowed.Load() < 50 {
		t.Fatalf("allowed = %d, want >= 50", allowed.Load())
	}
}
