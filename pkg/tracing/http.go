package tracing

import (
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"
)

// Transport wraps an outgoing HTTP transport: a client span per request (each retry is its own
// span) and the traceparent header for the server. Requests made outside a trace (background
// reconciliation) create no span. peer names the remote side in the span name ("bank POST").
func Transport(base http.RoundTripper, peer string) http.RoundTripper {
	return otelhttp.NewTransport(base,
		otelhttp.WithFilter(func(r *http.Request) bool { return trace.SpanContextFromContext(r.Context()).IsValid() }),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return peer + " " + r.Method }),
	)
}

// Handler wraps an incoming HTTP handler with a server span that continues the caller's trace.
// Span names use the method only: raw paths contain IDs (one name per payment is useless).
func Handler(h http.Handler, service string) http.Handler {
	return otelhttp.NewHandler(h, service,
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method + " " + service }),
	)
}
