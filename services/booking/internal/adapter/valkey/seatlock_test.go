package valkey_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/valkey"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/testutil/vktest"
)

var client *redis.Client

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping valkey integration tests in -short mode")
		os.Exit(0)
	}
	srv, err := vktest.Start(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	client = srv.Client
	code := m.Run()
	srv.Close()
	os.Exit(code)
}

func newLocker(ttl time.Duration) *valkey.SeatLocker {
	return valkey.NewSeatLocker(client, ttl, slog.New(slog.DiscardHandler))
}

func TestLockIsAllOrNothing(t *testing.T) {
	ctx := t.Context()
	l := newLocker(time.Minute)
	a, b, c := uuid.New(), uuid.New(), uuid.New()

	fence1, unlock1, err := l.Lock(ctx, []uuid.UUID{a, b})
	if err != nil {
		t.Fatal(err)
	}
	// Overlaps on b: must fail and must NOT leave c locked.
	if _, _, err := l.Lock(ctx, []uuid.UUID{b, c}); !errors.Is(err, app.ErrSeatsLocked) {
		t.Fatalf("overlapping lock: want ErrSeatsLocked, got %v", err)
	}
	fence2, unlock2, err := l.Lock(ctx, []uuid.UUID{c})
	if err != nil {
		t.Fatalf("c must still be free: %v", err)
	}
	if fence2 <= fence1 {
		t.Errorf("fencing tokens must grow: %d then %d", fence1, fence2)
	}
	unlock1(ctx)
	unlock2(ctx)

	if _, unlock, err := l.Lock(ctx, []uuid.UUID{a, b, c}); err != nil {
		t.Fatalf("after unlock all seats must be free: %v", err)
	} else {
		unlock(ctx)
	}
}

func TestStaleOwnerCannotUnlockNewOwner(t *testing.T) {
	ctx := t.Context()
	seat := uuid.New()

	_, staleUnlock, err := newLocker(50*time.Millisecond).Lock(ctx, []uuid.UUID{seat})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // the first lock expires

	_, unlock, err := newLocker(time.Minute).Lock(ctx, []uuid.UUID{seat})
	if err != nil {
		t.Fatalf("expired lock must be acquirable: %v", err)
	}
	defer unlock(ctx)

	staleUnlock(ctx) // must not delete the new owner's lock
	if _, _, err := newLocker(time.Minute).Lock(ctx, []uuid.UUID{seat}); !errors.Is(err, app.ErrSeatsLocked) {
		t.Errorf("stale unlock removed someone else's lock: %v", err)
	}
}

func TestConcurrentLockersExactlyOneWins(t *testing.T) {
	ctx := t.Context()
	l := newLocker(time.Minute)
	seat := uuid.New()

	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if _, _, err := l.Lock(ctx, []uuid.UUID{seat}); err == nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Errorf("%d lockers won, want exactly 1", wins.Load())
	}
}
