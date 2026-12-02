package grpcx

import (
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/stats"
)

// businessOnly skips health checks and reflection: a probe every few seconds is not worth a trace.
func businessOnly(info *stats.RPCTagInfo) bool { return !IsInfraMethod(info.FullMethodName) }

// ServerTracing starts a server span per call, continuing the caller's trace from the
// traceparent metadata (OpenTelemetry stats handler). Use it together with the interceptors.
func ServerTracing() grpc.ServerOption {
	return grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithFilter(businessOnly)))
}

// ClientTracing starts a client span per call and sends the trace context to the server.
func ClientTracing() grpc.DialOption {
	return grpc.WithStatsHandler(otelgrpc.NewClientHandler(otelgrpc.WithFilter(businessOnly)))
}
