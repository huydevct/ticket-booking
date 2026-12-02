package hub

import (
	"fmt"
	"testing"
)

// BenchmarkPublish measures one fan-out: delivering a seat update to every client watching an event
// (one channel send per client under a read lock) plus taking it out of each client's buffer, as
// the connection writers do. Receiving in the loop keeps buffers from filling up: a benchmark that
// publishes faster than real Kafka traffic would otherwise get its subscribers dropped.
//
//	go test -run '^$' -bench Publish -benchmem ./internal/hub/
func BenchmarkPublish(b *testing.B) {
	for _, n := range []int{1, 100, 10_000} {
		b.Run(fmt.Sprintf("subscribers=%d", n), func(b *testing.B) {
			h := New(64, nil)
			subs := make([]*Subscriber, n)
			for i := range subs {
				subs[i] = h.Subscribe("event")
			}
			msg := []byte(`{"type":"seats_changed"}`)
			b.ReportAllocs()
			for b.Loop() {
				if got := h.Publish("event", msg); got != n {
					b.Fatalf("delivered to %d of %d", got, n)
				}
				for _, s := range subs {
					<-s.Messages()
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(n), "ns/subscriber")
		})
	}
}
