// Package tracing sets up OpenTelemetry tracing and propagates W3C trace context
// (the traceparent/tracestate headers) through any string map, e.g. Kafka message headers.
//
// Until Phase 6 adds an exporter, spans are created and sampled but not sent anywhere: what matters
// now is that one trace ID follows a purchase across HTTP, the outbox, Kafka and both services,
// and that every log line carries it (see logx).
package tracing

import (
	"context"
	"net/http"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Setup installs a global tracer provider for the service and the W3C trace-context propagator.
// Call the returned function on shutdown.
func Setup(service string) func(context.Context) error {
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())),
		sdktrace.WithResource(resourceFor(service)),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return tp.Shutdown
}

// Tracer returns a named tracer from the global provider.
func Tracer(name string) trace.Tracer { return otel.Tracer(name) }

// Inject writes the trace context of ctx into headers.
func Inject(ctx context.Context, headers map[string]string) {
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(headers))
}

// Extract returns ctx carrying the remote trace context found in headers (if any).
func Extract(ctx context.Context, headers map[string]string) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(headers))
}

// IDs returns the trace and span IDs of the span in ctx, or empty strings.
func IDs(ctx context.Context) (traceID, spanID string) {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return "", ""
	}
	return sc.TraceID().String(), sc.SpanID().String()
}

// String is a shorthand for a string span attribute.
func String(k, v string) attribute.KeyValue { return attribute.String(k, v) }

// resourceFor describes the service emitting the spans (OpenTelemetry semantic convention service.name).
func resourceFor(service string) *resource.Resource {
	return resource.NewSchemaless(attribute.String("service.name", service))
}

// ExtractHTTP returns ctx carrying the remote trace context of an incoming HTTP request.
func ExtractHTTP(ctx context.Context, h http.Header) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(h))
}
