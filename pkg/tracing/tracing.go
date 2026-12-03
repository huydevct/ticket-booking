// Package tracing sets up OpenTelemetry tracing and propagates W3C trace context
// (the traceparent/tracestate headers) through any string map, e.g. Kafka message headers.
//
// Spans are exported over OTLP/HTTP when OTEL_EXPORTER_OTLP_ENDPOINT (or
// OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) is set, e.g. to Grafana Tempo at http://localhost:4318.
// Without it, spans are still created — trace IDs still reach logs, Kafka headers and exemplars —
// but nothing is sent anywhere. Everything else uses the standard OpenTelemetry variables:
// OTEL_TRACES_SAMPLER / OTEL_TRACES_SAMPLER_ARG (default parentbased_always_on), OTEL_SERVICE_NAME,
// OTEL_RESOURCE_ATTRIBUTES, OTEL_TRACES_EXPORTER=none.
package tracing

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Setup installs a global tracer provider for the service and the W3C trace-context propagator.
// Call the returned function on shutdown: it flushes the spans that are still buffered.
func Setup(ctx context.Context, service string) (func(context.Context) error, error) {
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", service), attribute.String("service.version", version())),
		resource.WithTelemetrySDK(),
		resource.WithHost(),
		resource.WithFromEnv(), // last: OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES win
	)
	if err != nil {
		return nil, fmt.Errorf("tracing resource: %w", err)
	}
	// No WithSampler: the SDK reads OTEL_TRACES_SAMPLER(_ARG) and defaults to parentbased_always_on.
	opts := []sdktrace.TracerProviderOption{sdktrace.WithResource(res)}
	if Exporting() {
		exp, err := otlptracehttp.New(ctx) // endpoint, headers, timeout, compression from OTEL_EXPORTER_OTLP_*
		if err != nil {
			return nil, fmt.Errorf("otlp exporter: %w", err)
		}
		opts = append(opts, sdktrace.WithBatcher(exp))
	}
	tp := sdktrace.NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return tp.Shutdown, nil
}

// Exporting reports whether Setup sends spans to an OTLP endpoint.
func Exporting() bool {
	if os.Getenv("OTEL_TRACES_EXPORTER") == "none" {
		return false
	}
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}

// Version is set at link time by image builds, where the source has no .git directory:
//
//	go build -ldflags "-X github.com/huydevct/ticket-booking/pkg/tracing.Version=$(git rev-parse --short=12 HEAD)"
var Version string

// version is Version, else the VCS revision the binary was built from ("dev" for go run without
// VCS info). It becomes the service.version attribute of every span.
func version() string {
	if Version != "" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 12 {
				return s.Value[:12]
			}
		}
	}
	return "dev"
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

// ExtractHTTP returns ctx carrying the remote trace context of an incoming HTTP request.
func ExtractHTTP(ctx context.Context, h http.Header) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(h))
}

// IDs returns the trace and span IDs of the span in ctx, or empty strings.
func IDs(ctx context.Context) (traceID, spanID string) {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return "", ""
	}
	return sc.TraceID().String(), sc.SpanID().String()
}

// SampledTraceID returns the trace ID of ctx if its span is sampled (exported), else "".
// Use it for exemplars: an exemplar pointing at a trace that was never exported is a dead link.
func SampledTraceID(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() || !sc.IsSampled() {
		return ""
	}
	return sc.TraceID().String()
}

// String is a shorthand for a string span attribute.
func String(k, v string) attribute.KeyValue { return attribute.String(k, v) }

// Int is a shorthand for an int span attribute.
func Int(k string, v int) attribute.KeyValue { return attribute.Int(k, v) }

// Fail marks span as failed with err.
func Fail(span trace.Span, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

// Start starts an internal span only when ctx already belongs to a trace. Background loops
// (polling, timers) would otherwise create a root span per tick and drown the real traces.
func Start(ctx context.Context, tracer trace.Tracer, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, trace.SpanFromContext(ctx) // a no-op span
	}
	return tracer.Start(ctx, name, opts...)
}
