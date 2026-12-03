package authn

import (
	"context"
	"errors"
	"testing"
	"time"
)

var cheap = Argon2idParams{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}

// TestArgon2idLimits: when every slot is taken, Hash and Verify wait at most MaxWait, then answer
// ErrBusy (503) instead of allocating more memory; a cancelled request stops waiting at once.
func TestArgon2idLimits(t *testing.T) {
	t.Parallel()
	a := NewArgon2id(cheap, Limits{Concurrency: 1, MaxWait: 50 * time.Millisecond})
	hash, err := a.Hash(t.Context(), "pw")
	if err != nil {
		t.Fatal(err)
	}

	a.slots <- struct{}{} // another request is hashing

	start := time.Now()
	if _, err := a.Hash(t.Context(), "pw"); !errors.Is(err, ErrBusy) {
		t.Fatalf("Hash with no free slot: err = %v, want ErrBusy", err)
	}
	if waited := time.Since(start); waited < 50*time.Millisecond {
		t.Errorf("gave up after %s, want MaxWait (50ms)", waited)
	}
	if _, err := a.Verify(t.Context(), "pw", hash); !errors.Is(err, ErrBusy) {
		t.Fatalf("Verify with no free slot: err = %v, want ErrBusy", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.Verify(ctx, "pw", hash); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled request: err = %v, want context.Canceled", err)
	}

	// The slot frees up while a request waits: it gets it.
	go func() { time.Sleep(10 * time.Millisecond); <-a.slots }()
	if ok, err := a.Verify(t.Context(), "pw", hash); err != nil || !ok {
		t.Fatalf("Verify after the slot was freed = %v, %v", ok, err)
	}
	if len(a.slots) != 0 {
		t.Errorf("%d slots still taken after every call returned", len(a.slots))
	}
}
