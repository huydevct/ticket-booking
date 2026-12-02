package hub_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"github.com/huydevct/ticket-booking/services/realtime/internal/hub"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func TestPublishReachesOnlyTheTopic(t *testing.T) {
	h := hub.New(4, nil)
	a1, a2, b := h.Subscribe("a"), h.Subscribe("a"), h.Subscribe("b")
	defer h.Unsubscribe(a1)
	defer h.Unsubscribe(a2)
	defer h.Unsubscribe(b)

	if n := h.Publish("a", []byte("x")); n != 2 {
		t.Fatalf("delivered to %d, want 2", n)
	}
	for _, s := range []*hub.Subscriber{a1, a2} {
		if got := string(<-s.Messages()); got != "x" {
			t.Errorf("got %q", got)
		}
	}
	select {
	case m := <-b.Messages():
		t.Errorf("other topic received %q", m)
	default:
	}
	if n := h.Publish("nobody", []byte("x")); n != 0 {
		t.Errorf("topic without subscribers delivered to %d", n)
	}
}

func TestSlowSubscriberIsDroppedOthersUnaffected(t *testing.T) {
	m := &counting{}
	h := hub.New(2, m)
	slow, fast := h.Subscribe("e"), h.Subscribe("e")
	defer h.Unsubscribe(fast)

	for i := range 3 {
		h.Publish("e", []byte{byte(i)})
		<-fast.Messages() // fast keeps up, slow never reads
	}
	select {
	case <-slow.Dropped():
	default:
		t.Fatal("the slow subscriber must be dropped when its buffer overflows")
	}
	select {
	case <-fast.Dropped():
		t.Fatal("the fast subscriber must not be dropped")
	default:
	}
	if h.Subscribers("e") != 1 || m.dropped.Load() != 1 {
		t.Errorf("subscribers %d, dropped %d", h.Subscribers("e"), m.dropped.Load())
	}
	// The slow one keeps what it buffered (in order) and can still be unsubscribed safely.
	if a, b := <-slow.Messages(), <-slow.Messages(); a[0] != 0 || b[0] != 1 {
		t.Errorf("buffered messages %v %v", a, b)
	}
	h.Unsubscribe(slow)
	if m.active.Load() != 1 {
		t.Errorf("active subscribers = %d, want 1", m.active.Load())
	}
}

func TestEmptyRoomsAreRemoved(t *testing.T) {
	h := hub.New(1, nil)
	s := h.Subscribe("e")
	h.Unsubscribe(s)
	h.Unsubscribe(s) // idempotent
	if h.Topics() != 0 {
		t.Errorf("topics = %d after the last subscriber left", h.Topics())
	}
}

// TestConcurrentUse is meant for -race: subscribe, publish and unsubscribe from many goroutines.
func TestConcurrentUse(t *testing.T) {
	h := hub.New(8, &counting{})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				h.Publish(fmt.Sprint("e", i%4), []byte("m"))
			}
		}
	})
	var clients sync.WaitGroup
	for i := range 50 {
		clients.Go(func() {
			s := h.Subscribe(fmt.Sprint("e", i%4))
			defer h.Unsubscribe(s)
			for range 20 {
				select {
				case <-s.Messages():
				case <-s.Dropped():
					return
				}
			}
		})
	}
	clients.Wait()
	close(stop)
	wg.Wait()
	if h.Topics() != 0 {
		t.Errorf("topics = %d after every client left", h.Topics())
	}
}

type counting struct{ active, dropped atomic.Int64 }

func (c *counting) Subscribed()   { c.active.Add(1) }
func (c *counting) Unsubscribed() { c.active.Add(-1) }
func (c *counting) Delivered(int) {}
func (c *counting) Dropped()      { c.dropped.Add(1) }
