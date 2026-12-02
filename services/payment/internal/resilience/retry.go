// Package resilience provides retries with exponential backoff and jitter, and a circuit breaker,
// for calls to unreliable dependencies (the bank).
package resilience

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"
)

// Policy configures Retry.
type Policy struct {
	MaxAttempts    int            // total attempts, including the first one
	InitialBackoff time.Duration  // upper bound of the first wait
	MaxBackoff     time.Duration  // cap of the upper bound
	Multiplier     float64        // growth of the upper bound per attempt (default 2)
	Rand           func() float64 // [0,1) source for jitter; nil = math/rand/v2
}

// Backoff returns the wait before attempt+1, using "full jitter":
// a uniformly random duration in [0, min(MaxBackoff, InitialBackoff·Multiplier^(attempt-1))).
//
// Without jitter, clients that failed together retry together and hit the recovering
// dependency in synchronized waves (thundering herd). Full jitter spreads them out.
func (p Policy) Backoff(attempt int) time.Duration {
	mult := p.Multiplier
	if mult < 1 {
		mult = 2
	}
	ceiling := float64(p.InitialBackoff) * math.Pow(mult, float64(attempt-1))
	if ceiling > float64(p.MaxBackoff) {
		ceiling = float64(p.MaxBackoff)
	}
	r := p.Rand
	if r == nil {
		r = rand.Float64
	}
	return time.Duration(r() * ceiling)
}

// permanentError marks an error that must not be retried.
type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Permanent wraps err so Retry returns it immediately. errors.Is/As still see through it.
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

// Retry calls fn until it succeeds, returns a permanent error, the attempts are used up,
// or ctx is done. It never starts a wait that would outlive ctx's deadline: if the next
// attempt cannot happen in time, it returns the last error right away.
func Retry(ctx context.Context, p Policy, fn func(ctx context.Context, attempt int) error) error {
	if p.MaxAttempts < 1 {
		p.MaxAttempts = 1
	}
	for attempt := 1; ; attempt++ {
		err := fn(ctx, attempt)
		if err == nil {
			return nil
		}
		if IsPermanent(err) {
			return err
		}
		if attempt >= p.MaxAttempts {
			return fmt.Errorf("gave up after %d attempts: %w", attempt, err)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%w (last error: %w)", ctx.Err(), err)
		}
		wait := p.Backoff(attempt)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
			return fmt.Errorf("%w (no time left to retry; last error: %w)", context.DeadlineExceeded, err)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w (last error: %w)", ctx.Err(), err)
		case <-timer.C:
		}
	}
}
