package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/huydevct/ticket-booking/pkg/tracing"
)

// Metrics are the RED metrics of the HTTP API:
//
//	http_server_requests_total{method, route, code}          rate and errors
//	http_server_request_duration_seconds{method, route}      duration (exemplars: trace_id)
//	http_server_active_requests                              saturation
//
// route is the matched pattern ("/v1/orders/{id}"), never the raw path: label values must come from
// a small, fixed set. One series per order ID (or per user) would grow without bound and take
// Prometheus down — that is what "cardinality explosion" means.
type Metrics struct {
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	active   prometheus.Gauge
}

// DurationBuckets are the latency histogram buckets. The SLO thresholds (0.5 s) must be one of them.
var DurationBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

// NewMetrics registers the HTTP metrics on reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "http_server_requests_total",
			Help: "HTTP requests handled, by method, route pattern and status code.",
		}, []string{"method", "route", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_server_request_duration_seconds",
			Help:    "Time to handle an HTTP request, by method and route pattern.",
			Buckets: DurationBuckets,
		}, []string{"method", "route"}),
		active: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "http_server_active_requests",
			Help: "HTTP requests being handled right now.",
		}),
	}
	reg.MustRegister(m.requests, m.duration, m.active)
	return m
}

type routeKey struct{}

// instrument records the metrics of a request and names its span after the route
// ("POST /v1/orders/{id}/confirm"), so traces of one endpoint group together; 5xx responses mark
// the span as an error. It sits outside recoverer and authenticate, so panics (500) and rejected
// tokens (401) are counted too.
func (m *Metrics) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.active.Inc()
		defer m.active.Dec()
		pattern := new(string) // filled in by capturePattern
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), routeKey{}, pattern)))
		elapsed := time.Since(start)

		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		route := "unmatched" // 404/405 from the mux and 401 before routing: never the raw path
		if *pattern != "" {
			_, route, _ = strings.Cut(*pattern, " ") // "POST /v1/orders" → "/v1/orders"
		}
		m.requests.WithLabelValues(r.Method, route, strconv.Itoa(rec.status)).Inc()
		tracing.Observe(r.Context(), m.duration.WithLabelValues(r.Method, route), elapsed.Seconds())

		span := trace.SpanFromContext(r.Context())
		span.SetName(r.Method + " " + route)
		span.SetAttributes(tracing.String("http.route", route), tracing.Int("http.response.status_code", rec.status))
		if rec.status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(rec.status))
		}
	})
}

// capturePattern wraps the router: http.ServeMux writes the matched pattern into the *http.Request it
// receives, and middleware further out only holds earlier copies of that request (r.WithContext).
// The deferred copy also runs when the handler panics.
func capturePattern(mux http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p, ok := r.Context().Value(routeKey{}).(*string); ok {
				*p = r.Pattern
			}
		}()
		mux.ServeHTTP(w, r)
	})
}
