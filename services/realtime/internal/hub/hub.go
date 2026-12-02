// Package hub fans messages out to the subscribers of a topic (an event ID) in memory.
//
// Backpressure: every subscriber has a bounded buffer. Publish never blocks — a subscriber whose
// buffer is full is too slow to keep up, so it is dropped (its Dropped channel closes) instead of
// slowing down everybody else or growing memory without limit. A dropped client reconnects and
// reloads the seat map; seat versions make the reload safe (ADR-0013).
package hub

import (
	"sync"
)

// Metrics observes the hub. All methods must be safe for concurrent use.
type Metrics interface {
	Subscribed()
	Unsubscribed()
	Delivered(n int)
	Dropped()
}

type noMetrics struct{}

func (noMetrics) Subscribed()   {}
func (noMetrics) Unsubscribed() {}
func (noMetrics) Delivered(int) {}
func (noMetrics) Dropped()      {}

// Hub routes messages to subscribers by topic.
type Hub struct {
	bufSize int
	metrics Metrics

	mu    sync.RWMutex
	rooms map[string]map[*Subscriber]struct{}
}

// New returns a hub whose subscribers buffer up to bufSize messages. metrics may be nil.
func New(bufSize int, metrics Metrics) *Hub {
	if bufSize < 1 {
		bufSize = 1
	}
	if metrics == nil {
		metrics = noMetrics{}
	}
	return &Hub{bufSize: bufSize, metrics: metrics, rooms: map[string]map[*Subscriber]struct{}{}}
}

// Subscriber receives the messages of one topic.
type Subscriber struct {
	topic   string
	ch      chan []byte
	dropped chan struct{}
	once    sync.Once
}

// Messages delivers the messages in publish order. It is never closed: stop reading when Dropped
// fires or the connection ends.
func (s *Subscriber) Messages() <-chan []byte { return s.ch }

// Dropped is closed when the hub dropped the subscriber because its buffer was full.
func (s *Subscriber) Dropped() <-chan struct{} { return s.dropped }

// Subscribe registers a subscriber for topic. Call Unsubscribe when done.
func (h *Hub) Subscribe(topic string) *Subscriber {
	s := &Subscriber{topic: topic, ch: make(chan []byte, h.bufSize), dropped: make(chan struct{})}
	h.mu.Lock()
	room := h.rooms[topic]
	if room == nil {
		room = map[*Subscriber]struct{}{}
		h.rooms[topic] = room
	}
	room[s] = struct{}{}
	h.mu.Unlock()
	h.metrics.Subscribed()
	return s
}

// Unsubscribe removes s. Safe to call more than once and after the hub dropped s.
func (h *Hub) Unsubscribe(s *Subscriber) {
	if h.remove(s) {
		h.metrics.Unsubscribed()
	}
}

func (h *Hub) remove(s *Subscriber) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	room := h.rooms[s.topic]
	if _, ok := room[s]; !ok {
		return false
	}
	delete(room, s)
	if len(room) == 0 {
		delete(h.rooms, s.topic) // no empty rooms left behind by events nobody watches any more
	}
	return true
}

// Publish sends msg to every subscriber of topic without blocking and returns how many received
// it. Subscribers with a full buffer are dropped. msg is shared: subscribers must not modify it.
func (h *Hub) Publish(topic string, msg []byte) (delivered int) {
	var slow []*Subscriber
	h.mu.RLock()
	for s := range h.rooms[topic] {
		select {
		case s.ch <- msg:
			delivered++
		default:
			slow = append(slow, s)
		}
	}
	h.mu.RUnlock()

	for _, s := range slow {
		if h.remove(s) {
			s.once.Do(func() { close(s.dropped) })
			h.metrics.Dropped()
			h.metrics.Unsubscribed()
		}
	}
	h.metrics.Delivered(delivered)
	return delivered
}

// Subscribers returns the number of subscribers of topic.
func (h *Hub) Subscribers(topic string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.rooms[topic])
}

// Topics returns the number of topics with at least one subscriber.
func (h *Hub) Topics() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.rooms)
}
