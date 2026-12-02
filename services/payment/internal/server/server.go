// Package server wires the payment service together. cmd/api, cmd/worker and the e2e tests
// share it so they all run the exact same wiring.
package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"

	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
	"github.com/huydevct/ticket-booking/pkg/grpcx"
	"github.com/huydevct/ticket-booking/pkg/svcauth"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/bank"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/grpcapi"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/config"
	"github.com/huydevct/ticket-booking/services/payment/internal/resilience"
)

// NewRegistry returns a Prometheus registry with the Go runtime and process collectors.
func NewRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return reg
}

// NewBank builds the bank client from configuration.
func NewBank(cfg config.Bank, reg prometheus.Registerer, logger *slog.Logger) (*bank.Client, error) {
	return bank.New(bank.Config{
		BaseURL:        cfg.URL,
		AttemptTimeout: cfg.AttemptTimeout,
		Retry: resilience.Policy{
			MaxAttempts: cfg.MaxAttempts, InitialBackoff: cfg.BackoffInitial, MaxBackoff: cfg.BackoffMax, Multiplier: 2,
		},
		Breaker: resilience.BreakerConfig{FailureThreshold: cfg.BreakerThreshold, OpenTimeout: cfg.BreakerOpenTimeout},
	}, reg, logger)
}

// NewService builds the payment use cases on a pool and a bank.
func NewService(pool *pgxpool.Pool, b app.Bank, clk app.Clock, logger *slog.Logger, maxCall time.Duration) *app.Service {
	store := postgres.NewStore(pool, clk.Now)
	return app.NewService(store.Repos(), store, b, clk, logger, app.ServiceConfig{MaxCallDuration: maxCall})
}

// Deps are the runtime dependencies of the API.
type Deps struct {
	Config   config.Config
	Pool     *pgxpool.Pool
	Clock    app.Clock
	Logger   *slog.Logger
	Registry *prometheus.Registry
}

// Server is the assembled payment API.
type Server struct {
	GRPC    *grpc.Server
	Health  *health.Server
	Admin   http.Handler // /metrics, /healthz, /readyz
	Service *app.Service
	Bank    *bank.Client
}

// New assembles the gRPC server.
func New(d Deps) (*Server, error) {
	bankClient, err := NewBank(d.Config.Bank, d.Registry, d.Logger)
	if err != nil {
		return nil, err
	}
	svc := NewService(d.Pool, bankClient, d.Clock, d.Logger, d.Config.MaxCallDuration)

	verifier, err := svcauth.NewVerifier(svcauth.VerifierConfig{
		Secret: []byte(d.Config.Auth.Secret), Audience: "payment", AllowedCallers: d.Config.Auth.AllowedCallers,
	})
	if err != nil {
		return nil, fmt.Errorf("create service token verifier: %w", err)
	}

	metrics := grpcx.NewServerMetrics(d.Registry)
	srv := grpc.NewServer(
		grpc.ChainUnaryInterceptor(
			grpcx.UnaryServerRequestID(),
			grpcx.UnaryServerLogging(d.Logger),
			metrics.UnaryInterceptor(),
			grpcx.UnaryServerRecovery(d.Logger),
			grpcx.UnaryServerAuth(verifier),
		),
		// Close idle connections and reject clients that ping too aggressively.
		grpc.KeepaliveParams(keepalive.ServerParameters{MaxConnectionIdle: 5 * time.Minute, Time: time.Minute}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	)
	paymentv1.RegisterPaymentServiceServer(srv, grpcapi.New(svc, d.Logger))

	healthSrv := health.NewServer()
	healthpb.RegisterHealthServer(srv, healthSrv)
	healthSrv.SetServingStatus(paymentv1.PaymentService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	if d.Config.Reflection {
		reflection.Register(srv)
	}

	return &Server{
		GRPC: srv, Health: healthSrv, Service: svc, Bank: bankClient,
		Admin: AdminHandler(d.Registry, d.Pool.Ping),
	}, nil
}

// AdminHandler serves Prometheus metrics and health endpoints on the admin port.
func AdminHandler(reg *prometheus.Registry, ready func(context.Context) error) http.Handler {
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
