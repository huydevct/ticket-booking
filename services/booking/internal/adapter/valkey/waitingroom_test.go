package valkey_test

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/valkey"
)

var t0 = time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)

func TestWaitingRoomAdmitsInOrderAtTheRate(t *testing.T) {
	ctx := t.Context()
	room := valkey.NewWaitingRoom(client, 2, time.Second) // 2 users per second
	event, closes := uuid.New(), t0.Add(time.Hour)
	users := make([]uuid.UUID, 5)
	for i := range users {
		users[i] = uuid.New()
		if _, err := room.Enter(ctx, event, users[i], t0, closes); err != nil {
			t.Fatal(err)
		}
	}

	// The first visitor opened the room: the first batch is in at once, the rest wait in join order.
	want := []struct {
		admitted bool
		ahead    int
	}{{true, 0}, {true, 0}, {false, 0}, {false, 1}, {false, 2}}
	for i, u := range users {
		p, ok, err := room.Place(ctx, event, u, t0)
		if err != nil || !ok {
			t.Fatalf("user %d: %v %v", i, ok, err)
		}
		if p.Admitted != want[i].admitted || p.Ahead != want[i].ahead || p.Size != 5 {
			t.Errorf("user %d at t0: %+v, want admitted=%v ahead=%d", i, p, want[i].admitted, want[i].ahead)
		}
	}
	if p, _, _ := room.Place(ctx, event, users[4], t0); p.Wait != 2*time.Second {
		t.Errorf("user 4 waits %v, want 2s (2 ahead at 2/s, then its own batch)", p.Wait)
	}

	// One tick later two more are in; joining again keeps the place.
	if _, err := room.Enter(ctx, event, users[3], t0.Add(time.Second), closes); err != nil {
		t.Fatal(err)
	}
	for i, wantAdmitted := range []bool{true, true, true, true, false} {
		p, _, _ := room.Place(ctx, event, users[i], t0.Add(1500*time.Millisecond))
		if p.Admitted != wantAdmitted {
			t.Errorf("user %d after 1 tick: admitted=%v, want %v", i, p.Admitted, wantAdmitted)
		}
	}

	if _, ok, err := room.Place(ctx, event, uuid.New(), t0); ok || err != nil {
		t.Errorf("unknown user: ok=%v err=%v", ok, err)
	}
}

// TestWaitingRoomDoesNotBankCapacity: when the queue was short, the unused admissions are not
// saved up — a crowd arriving later is still let in at the steady rate.
func TestWaitingRoomDoesNotBankCapacity(t *testing.T) {
	ctx := t.Context()
	room := valkey.NewWaitingRoom(client, 1, time.Second)
	event, closes := uuid.New(), t0.Add(time.Hour)
	if _, err := room.Enter(ctx, event, uuid.New(), t0, closes); err != nil {
		t.Fatal(err)
	}
	later := t0.Add(time.Minute) // 60 ticks without anyone waiting
	var last uuid.UUID
	for range 5 {
		last = uuid.New()
		if _, err := room.Enter(ctx, event, last, later, closes); err != nil {
			t.Fatal(err)
		}
	}
	p, _, _ := room.Place(ctx, event, last, later)
	if p.Admitted || p.Ahead != 3 {
		t.Errorf("crowd after a quiet minute: %+v, want 3 ahead (only one admitted per tick)", p)
	}
}

func TestWaitingRoomConcurrentJoinsGetDistinctPlaces(t *testing.T) {
	ctx := t.Context()
	room := valkey.NewWaitingRoom(client, 1, time.Hour) // only the first is admitted
	event, closes := uuid.New(), t0.Add(time.Hour)
	const n = 50
	ahead := make(chan int, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			p, err := room.Enter(ctx, event, uuid.New(), t0, closes)
			if err != nil {
				t.Error(err)
				return
			}
			if p.Admitted {
				ahead <- -1
				return
			}
			ahead <- p.Ahead
		})
	}
	wg.Wait()
	close(ahead)
	seen := map[int]bool{}
	for a := range ahead {
		if seen[a] {
			t.Fatalf("two users got the same place %d", a)
		}
		seen[a] = true
	}
	if len(seen) != n {
		t.Errorf("got %d distinct places, want %d", len(seen), n)
	}
}
