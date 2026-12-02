package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// BenchmarkSeatMapEncoding measures the CPU side of GET /v1/events/{id}/seats for a 5000-seat
// venue (the largest one a request may create): mapping to the response and encoding the JSON.
//
//	go test -run '^$' -bench SeatMap -benchmem -cpuprofile cpu.out ./internal/adapter/httpapi/
//	go tool pprof -top cpu.out
func BenchmarkSeatMapEncoding(b *testing.B) {
	now := time.Now()
	seats := make([]domain.Seat, 5000)
	for i := range seats {
		seats[i] = domain.Seat{
			ID: uuid.Must(uuid.NewV7()), Section: "A", Row: "R" + string(rune('A'+i/100%26)), Number: i%100 + 1,
			PriceAmount: 1_500_000, Status: domain.SeatAvailable, Version: int64(i % 3),
		}
	}
	eventID := uuid.Must(uuid.NewV7())
	b.ReportAllocs()
	for b.Loop() {
		if err := json.NewEncoder(io.Discard).Encode(toSeatsResponse(eventID, seats, now)); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkObservabilityOverhead compares a request through the bare router with the same request
// through what every request pays for observability: a sampled span, the route metrics with an
// exemplar. It answers "how much does instrumentation cost per request?" with a number.
func BenchmarkObservabilityOverhead(b *testing.B) {
	otel.SetTracerProvider(sdktrace.NewTracerProvider()) // sampled spans, no exporter
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/orders/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handlers := map[string]http.Handler{
		"bare":         mux,
		"instrumented": traceRequests(NewMetrics(prometheus.NewRegistry()).instrument(capturePattern(mux))),
	}
	for _, name := range []string{"bare", "instrumented"} {
		b.Run(name, func(b *testing.B) {
			h := handlers[name]
			req := httptest.NewRequest(http.MethodGet, "/v1/orders/0193d6a4-6b8e-7c3a-9f1e-2b7d8c9e0a11", nil)
			b.ReportAllocs()
			for b.Loop() {
				h.ServeHTTP(httptest.NewRecorder(), req)
			}
		})
	}
}
