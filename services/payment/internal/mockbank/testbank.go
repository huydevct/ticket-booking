package mockbank

import (
	"sync"
)

// Script returns a random source for WithRand that makes the fault "roll" of the n-th request
// equal rolls[n] (latency jitter is always 0). After the script, every roll is 0.999 (no fault).
// Useful in tests to choose exactly which request fails and how.
func Script(rolls ...float64) func() float64 {
	var mu sync.Mutex
	i, jitter := 0, false
	return func() float64 {
		mu.Lock()
		defer mu.Unlock()
		if jitter { // inject draws (roll, jitter) per request
			jitter = false
			return 0
		}
		jitter = true
		if i < len(rolls) {
			i++
			return rolls[i-1]
		}
		return 0.999
	}
}

// Rolls that select a fault when the rates are 0.1 each (see TestFaults).
const (
	RollFailBefore = 0.05
	RollFailAfter  = 0.15
	RollHang       = 0.25
	RollOK         = 0.999
)

// TestFaults are faults with no latency and 10% of each failure; combine with Script to pick one.
func TestFaults() Faults {
	return Faults{FailBeforeRate: 0.1, FailAfterRate: 0.1, HangRate: 0.1, HangDuration: Duration(10e9), DeclineAbove: 50_000_000}
}
