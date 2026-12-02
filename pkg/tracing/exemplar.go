package tracing

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
)

// Observe records v on a Prometheus histogram and, when ctx belongs to a sampled trace, attaches its
// trace ID as an exemplar ({trace_id="…"}). Prometheus keeps a few exemplars per series; Grafana
// draws them as dots on latency graphs, and clicking one opens the trace in Tempo.
// Exemplars are only exposed in the OpenMetrics format (pkg/admin enables it).
func Observe(ctx context.Context, o prometheus.Observer, v float64) {
	if id := SampledTraceID(ctx); id != "" {
		if eo, ok := o.(prometheus.ExemplarObserver); ok {
			eo.ObserveWithExemplar(v, prometheus.Labels{"trace_id": id})
			return
		}
	}
	o.Observe(v)
}
