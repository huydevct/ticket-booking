package tracing

import (
	"context"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestQueryName(t *testing.T) {
	t.Parallel()
	tests := []struct{ sql, want string }{
		{"-- name: GetOrder :one\nSELECT * FROM orders WHERE id = $1", "GetOrder"},
		{"  -- name: ListSeats :many\nSELECT 1", "ListSeats"},
		{"begin", "BEGIN"},
		{"commit", "COMMIT"},
		{"SELECT pg_try_advisory_xact_lock($1)", "SELECT"},
		{"\n\t\t\tSELECT id FROM outbox_messages", "SELECT"},
		{"-- some comment\nUPDATE seats SET x = 1", "UPDATE"},
		{"INSERT\nINTO t VALUES (1)", "INSERT"},
		{"", "query"},
	}
	for _, tt := range tests {
		if got := QueryName(tt.sql); got != tt.want {
			t.Errorf("QueryName(%q) = %q, want %q", tt.sql, got, tt.want)
		}
	}
}

func TestStartNeedsAParent(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	tracer := tp.Tracer("test")

	_, span := Start(context.Background(), tracer, "orphan")
	span.End()
	if n := len(rec.Ended()); n != 0 {
		t.Fatalf("a span without a parent was recorded (%d spans)", n)
	}

	ctx, root := tracer.Start(context.Background(), "root")
	ctx, child := Start(ctx, tracer, "child")
	child.End()
	root.End()
	spans := rec.Ended()
	if len(spans) != 2 || spans[0].Name() != "child" || spans[0].Parent().SpanID() != root.SpanContext().SpanID() {
		t.Fatalf("child span not recorded under root: %v", spans)
	}
	if got := SampledTraceID(ctx); got != root.SpanContext().TraceID().String() {
		t.Fatalf("SampledTraceID = %q", got)
	}
	if SampledTraceID(context.Background()) != "" {
		t.Fatal("SampledTraceID without a span must be empty")
	}
}
