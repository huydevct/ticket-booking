package resilience

import (
	"errors"
	"sync"
	"time"
)

// State is the state of a circuit breaker.
type State int

// Breaker states.
const (
	// Closed: calls go through; consecutive failures are counted.
	Closed State = iota
	// Open: calls fail fast without touching the dependency, giving it time to recover.
	Open
	// HalfOpen: after OpenTimeout one probe call is let through; its result closes or reopens the circuit.
	HalfOpen
)

func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case Open:
		return "open"
	case HalfOpen:
		return "half-open"
	}
	return "unknown"
}

// Outcome is the result of a call made through the breaker.
type Outcome int

// Call outcomes.
const (
	Success Outcome = iota // the dependency worked (including business errors such as a declined charge)
	Failure                // the dependency is unhealthy (timeout, connection error, 5xx)
	Ignore                 // says nothing about the dependency (e.g. our own caller cancelled)
)

// ErrOpen is returned by Allow while the circuit is open.
var ErrOpen = errors.New("circuit breaker is open")

// BreakerConfig configures a Breaker.
type BreakerConfig struct {
	FailureThreshold int           // consecutive failures that open the circuit
	OpenTimeout      time.Duration // how long to stay open before probing
	Now              func() time.Time
	OnStateChange    func(from, to State)
}

// Breaker is a consecutive-failures circuit breaker. Safe for concurrent use.
//
// Why: when the bank is down, every request would otherwise wait for its full timeout and
// retries, piling up goroutines and connections (and hammering the bank while it tries to
// recover). Failing fast keeps our latency low and gives the bank room.
type Breaker struct {
	cfg BreakerConfig

	mu         sync.Mutex
	state      State
	failures   int
	openedAt   time.Time
	probing    bool
	generation uint64 // bumped on every state change; results from older generations are ignored
}

// NewBreaker returns a closed breaker.
func NewBreaker(cfg BreakerConfig) *Breaker {
	if cfg.FailureThreshold < 1 {
		cfg.FailureThreshold = 1
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Breaker{cfg: cfg}
}

// State returns the current state (moving from open to half-open if the timeout has passed).
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refresh()
	return b.state
}

// Allow asks permission for one call. On success the caller must report the outcome with done.
func (b *Breaker) Allow() (done func(Outcome), err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refresh()

	switch b.state {
	case Open:
		return nil, ErrOpen
	case HalfOpen:
		if b.probing {
			return nil, ErrOpen // one probe at a time
		}
		b.probing = true
	case Closed:
	}
	gen := b.generation
	var once sync.Once
	return func(o Outcome) { once.Do(func() { b.record(gen, o) }) }, nil
}

func (b *Breaker) record(gen uint64, o Outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if gen != b.generation {
		return // the call started before the last state change; its result is stale
	}
	switch b.state {
	case HalfOpen:
		b.probing = false
		switch o {
		case Success:
			b.setState(Closed)
		case Failure:
			b.setState(Open)
		case Ignore: // let another probe try
		}
	case Closed:
		switch o {
		case Success:
			b.failures = 0
		case Failure:
			b.failures++
			if b.failures >= b.cfg.FailureThreshold {
				b.setState(Open)
			}
		case Ignore:
		}
	case Open:
	}
}

// refresh moves an open breaker to half-open once OpenTimeout has passed. Caller holds mu.
func (b *Breaker) refresh() {
	if b.state == Open && !b.cfg.Now().Before(b.openedAt.Add(b.cfg.OpenTimeout)) {
		b.setState(HalfOpen)
	}
}

// setState changes state. Caller holds mu.
func (b *Breaker) setState(to State) {
	from := b.state
	b.state = to
	b.generation++
	b.failures = 0
	b.probing = false
	if to == Open {
		b.openedAt = b.cfg.Now()
	}
	if b.cfg.OnStateChange != nil && from != to {
		b.cfg.OnStateChange(from, to)
	}
}
