package grpcx

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"

	"github.com/huydevct/ticket-booking/pkg/tracing"
)

// ServerMetrics records RED metrics (rate, errors, duration) for every unary call.
// Durations carry the trace ID as an exemplar, so a slow bucket in Grafana links to a trace.
type ServerMetrics struct {
	handled *prometheus.CounterVec
	latency *prometheus.HistogramVec
}

// NewServerMetrics registers the gRPC server metrics on reg.
func NewServerMetrics(reg prometheus.Registerer) *ServerMetrics {
	m := &ServerMetrics{
		handled: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "grpc_server_handled_total",
			Help: "Unary gRPC calls completed on the server, by method and status code.",
		}, []string{"grpc_method", "grpc_code"}),
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "grpc_server_handling_seconds",
			Help:    "Duration of unary gRPC calls on the server.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
		}, []string{"grpc_method"}),
	}
	reg.MustRegister(m.handled, m.latency)
	return m
}

// UnaryInterceptor returns the interceptor that records the metrics.
func (m *ServerMetrics) UnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		tracing.Observe(ctx, m.latency.WithLabelValues(info.FullMethod), time.Since(start).Seconds())
		m.handled.WithLabelValues(info.FullMethod, status.Code(err).String()).Inc()
		return resp, err
	}
}
