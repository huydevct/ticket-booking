package feed

import (
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	bookingv1 "github.com/huydevct/ticket-booking/gen/go/booking/v1"
)

// BenchmarkEncode measures turning one Kafka record (protojson) into the client JSON message.
// It runs once per record and replica — not once per client: the hub shares the bytes.
func BenchmarkEncode(b *testing.B) {
	m := &bookingv1.SeatsChanged{EventId: "0193d6a4-6b8e-7c3a-9f1e-2b7d8c9e0a11"}
	for range 4 { // an order holds up to 10 seats; 4 is typical
		m.Seats = append(m.Seats, &bookingv1.SeatState{SeatId: "0193d6a4-6b8e-7c3a-9f1e-2b7d8c9e0a12", Status: "held", Version: 3})
	}
	payload, err := protojson.Marshal(m)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := Encode(payload); err != nil {
			b.Fatal(err)
		}
	}
}
