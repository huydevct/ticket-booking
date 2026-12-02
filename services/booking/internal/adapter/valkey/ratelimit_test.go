package valkey_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/valkey"
)

func TestTokenBucket(t *testing.T) {
	ctx := t.Context()
	now := t0
	l := valkey.NewRateLimiter(client, 2, 3, func() time.Time { return now }) // 2/s, burst 3
	key := uuid.NewString()

	for i := range 3 {
		d, err := l.Allow(ctx, key)
		if err != nil || !d.Allowed || d.Remaining != 2-i || d.Limit != 3 {
			t.Fatalf("burst request %d: %+v %v", i, d, err)
		}
	}
	d, _ := l.Allow(ctx, key)
	if d.Allowed || d.RetryAfter != 500*time.Millisecond {
		t.Fatalf("over the burst: %+v, want refused with retry after 500ms", d)
	}

	now = now.Add(500 * time.Millisecond) // refilled one token
	if d, _ := l.Allow(ctx, key); !d.Allowed {
		t.Fatalf("after refill: %+v", d)
	}
	if d, _ := l.Allow(ctx, key); d.Allowed {
		t.Fatal("refill must give exactly one token")
	}

	now = now.Add(time.Hour) // refill is capped at the burst
	allowed := 0
	for range 10 {
		if d, _ := l.Allow(ctx, key); d.Allowed {
			allowed++
		}
	}
	if allowed != 3 {
		t.Errorf("after a long pause %d requests passed, want the burst (3)", allowed)
	}

	if d, _ := l.Allow(ctx, uuid.NewString()); !d.Allowed {
		t.Error("buckets are per key")
	}
}

func TestTokenBucketIsAtomic(t *testing.T) {
	ctx := t.Context()
	l := valkey.NewRateLimiter(client, 0.001, 10, func() time.Time { return t0 })
	key := uuid.NewString()
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if d, err := l.Allow(ctx, key); err == nil && d.Allowed {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if allowed.Load() != 10 {
		t.Errorf("%d of 100 concurrent requests passed, want exactly the burst (10)", allowed.Load())
	}
}
