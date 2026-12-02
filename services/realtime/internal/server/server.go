// Package server wires the realtime service: Kafka feed → hub → WebSocket handler, plus metrics.
// It is shared by cmd/api and the end-to-end tests so both run the same wiring.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/services/realtime/internal/config"
	"github.com/huydevct/ticket-booking/services/realtime/internal/feed"
	"github.com/huydevct/ticket-booking/services/realtime/internal/hub"
	"github.com/huydevct/ticket-booking/services/realtime/internal/ws"
)

// Server is the assembled service.
type Server struct {
	Handler http.Handler // public: the WebSocket endpoint
	Admin   http.Handler // /metrics, /healthz, /readyz
	Hub     *hub.Hub
	WS      *ws.Handler
	Feed    *feed.Feed
}

// New assembles the service on a Kafka tail reader (kafkax.NewTailReader).
func New(cfg config.Config, reader *kgo.Client, reg *prometheus.Registry, logger *slog.Logger) *Server {
	m := newMetrics(reg)
	h := hub.New(cfg.WS.ClientBuffer, m)
	wsh := ws.New(ws.Config{
		PingInterval: cfg.WS.PingInterval, PingTimeout: cfg.WS.PingTimeout, WriteTimeout: cfg.WS.WriteTimeout,
		MaxConnections: cfg.WS.MaxConnections, AllowedOrigins: cfg.WS.AllowedOrigins,
	}, h, logger, m)
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "realtime_watched_events", Help: "Events with at least one connected client.",
	}, func() float64 { return float64(h.Topics()) }))

	mux := http.NewServeMux()
	mux.Handle("GET /v1/events/{id}/seats/live", wsh)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

	return &Server{
		Handler: mux,
		Admin:   adminHandler(reg, func(ctx context.Context) error { return kafkax.Ping(ctx, reader) }),
		Hub:     h,
		WS:      wsh,
		Feed:    feed.New(reader, h, logger, m),
	}
}

// NewRegistry returns a metrics registry with the Go runtime and process collectors.
func NewRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return reg
}

func adminHandler(reg *prometheus.Registry, ready func(context.Context) error) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := ready(ctx); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// metrics implements hub.Metrics, ws.Metrics and feed.Metrics.
type metrics struct {
	connections prometheus.Gauge
	opened      prometheus.Counter
	closed      *prometheus.CounterVec
	rejected    *prometheus.CounterVec
	subscribers prometheus.Gauge
	sent        prometheus.Counter
	dropped     prometheus.Counter
	records     *prometheus.CounterVec
	delay       prometheus.Histogram
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		connections: prometheus.NewGauge(prometheus.GaugeOpts{Name: "realtime_connections", Help: "Open WebSocket connections."}),
		opened:      prometheus.NewCounter(prometheus.CounterOpts{Name: "realtime_connections_opened_total", Help: "WebSocket connections accepted."}),
		closed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "realtime_connections_closed_total", Help: "WebSocket connections closed, by reason.",
		}, []string{"reason"}),
		rejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "realtime_connections_rejected_total", Help: "Connection attempts refused, by reason.",
		}, []string{"reason"}),
		subscribers: prometheus.NewGauge(prometheus.GaugeOpts{Name: "realtime_subscribers", Help: "Hub subscribers."}),
		sent:        prometheus.NewCounter(prometheus.CounterOpts{Name: "realtime_messages_enqueued_total", Help: "Messages handed to client buffers."}),
		dropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "realtime_slow_clients_dropped_total", Help: "Clients disconnected because their buffer was full.",
		}),
		records: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "realtime_feed_records_total", Help: "Seat event records consumed, by outcome.",
		}, []string{"outcome"}),
		delay: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "realtime_feed_delay_seconds", Help: "Time from the record's creation in Kafka to its fan-out.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}),
	}
	reg.MustRegister(m.connections, m.opened, m.closed, m.rejected, m.subscribers, m.sent, m.dropped, m.records, m.delay)
	return m
}

func (m *metrics) Opened()                { m.connections.Inc(); m.opened.Inc() }
func (m *metrics) Closed(reason string)   { m.connections.Dec(); m.closed.WithLabelValues(reason).Inc() }
func (m *metrics) Rejected(reason string) { m.rejected.WithLabelValues(reason).Inc() }
func (m *metrics) Subscribed()            { m.subscribers.Inc() }
func (m *metrics) Unsubscribed()          { m.subscribers.Dec() }
func (m *metrics) Delivered(n int)        { m.sent.Add(float64(n)) }
func (m *metrics) Dropped()               { m.dropped.Inc() }
func (m *metrics) Record(outcome string)  { m.records.WithLabelValues(outcome).Inc() }
func (m *metrics) Delay(d time.Duration)  { m.delay.Observe(d.Seconds()) }
