package e2e

import (
	"context"
	"slices"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/payment/internal/mockbank"
)

// TestTraceCrossesGRPCAndBank checks the gRPC hop of a checkout trace: the caller's span continues
// in the payment service (client span → server span), down to the SQL statements and the bank call,
// which itself continues in the bank (traceparent over HTTP). Slow bank attempts and retries are
// therefore visible as separate spans inside the trace of the payment.
func TestTraceCrossesGRPCAndBank(t *testing.T) {
	e := newEnv(t, options{faults: mockbank.TestFaults(), rand: mockbank.Script()})

	ctx, root := tracing.Tracer("test").Start(context.Background(), "saga step")
	if _, err := e.client.Charge(ctx, e.chargeReq(100_000)); err != nil {
		t.Fatal(err)
	}
	root.End()

	byName := map[string]sdktrace.ReadOnlySpan{}
	var names []string
	for _, s := range spans.Ended() {
		if s.SpanContext().TraceID() == root.SpanContext().TraceID() {
			byName[s.Name()] = s
			names = append(names, s.Name())
		}
	}
	var client, server sdktrace.ReadOnlySpan
	for _, s := range spans.Ended() {
		if s.SpanContext().TraceID() != root.SpanContext().TraceID() || s.Name() != "payment.v1.PaymentService/Charge" {
			continue
		}
		if s.SpanKind() == trace.SpanKindClient {
			client = s
		} else {
			server = s
		}
	}
	if client == nil || server == nil || client == server {
		t.Fatalf("missing gRPC client/server spans; trace: %v", names)
	}
	if client.Parent().SpanID() != root.SpanContext().SpanID() || server.Parent().SpanID() != client.SpanContext().SpanID() {
		t.Fatal("gRPC spans are not chained root → client → server")
	}
	bankCall, bankServer := byName["bank POST"], byName["POST mockbank"]
	if bankCall == nil || bankServer == nil {
		t.Fatalf("missing bank spans; trace: %v", names)
	}
	if bankServer.Parent().SpanID() != bankCall.SpanContext().SpanID() {
		t.Fatal("the bank's span does not continue the payment service's bank call")
	}
	if !slices.ContainsFunc(names, func(n string) bool { return n == "pg BEGIN" }) {
		t.Fatalf("no SQL spans; trace: %v", names)
	}
}
