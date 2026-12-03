// Package server wires adapters and use cases into a ready-to-serve HTTP handler.
// It is shared by cmd/api and the end-to-end tests so both run the exact same wiring.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/huydevct/ticket-booking/pkg/admin"
	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/migrate"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/authn"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/httpapi"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/valkey"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/config"
	"github.com/huydevct/ticket-booking/services/booking/migrations"
)

// Deps are the runtime dependencies of the server.
type Deps struct {
	Config         config.Config
	Pool           *pgxpool.Pool
	Valkey         *redis.Client // nil when VALKEY_URL is not set
	Clock          clock.Clock
	Logger         *slog.Logger
	PasswordParams authn.Argon2idParams
	// Registry receives the HTTP metrics; nil creates a private one (tests).
	Registry *prometheus.Registry
}

// Server is the assembled application.
type Server struct {
	Handler   http.Handler
	Admin     http.Handler // /metrics, /healthz, /readyz, /debug/pprof on the admin port
	Readiness *httpapi.Readiness
	Orders    *app.OrderService
	Expirer   *app.OrderExpirer
}

// New assembles the application.
func New(d Deps) (*Server, error) {
	store := postgres.NewStore(d.Pool, d.Clock.Now)
	repos := store.Repos()

	tokens := authn.NewJWT(authn.JWTConfig{
		Secret:   []byte(d.Config.Auth.JWTSecret),
		Issuer:   d.Config.Auth.JWTIssuer,
		Audience: d.Config.Auth.JWTAudience,
		TTL:      d.Config.Auth.AccessTokenTTL,
	}, d.Clock.Now)

	authSvc, err := app.NewAuthService(repos, store, authn.NewArgon2id(d.PasswordParams, authn.Limits{
		Concurrency: d.Config.Auth.HashConcurrency, MaxWait: d.Config.Auth.HashMaxWait,
	}), tokens,
		d.Clock, d.Config.Auth.RefreshTokenTTL, d.Logger)
	if err != nil {
		return nil, fmt.Errorf("create auth service: %w", err)
	}

	admission := authn.NewAdmission([]byte(d.Config.Auth.JWTSecret), d.Config.Auth.JWTIssuer, d.Config.WaitingRoom.AdmissionTTL)
	orderCfg := app.OrderServiceConfig{
		HoldTTL: d.Config.Orders.HoldTTL, Saga: SagaConfig(d.Config.Saga), Admission: admission,
	}
	switch d.Config.Orders.HoldStrategy {
	case app.StrategyConditional:
		orderCfg.Holder = app.ConditionalHolder{}
	case app.StrategyPessimistic:
		orderCfg.Holder = app.PessimisticHolder{}
	case app.StrategyRedis:
		if d.Valkey == nil {
			return nil, errors.New("hold strategy redis needs a Valkey client")
		}
		orderCfg.Holder = app.RedisHolder{}
		orderCfg.Locker = valkey.NewSeatLocker(d.Valkey, d.Config.Orders.SeatLockTTL, d.Logger)
	default:
		return nil, fmt.Errorf("unknown hold strategy %q", d.Config.Orders.HoldStrategy)
	}
	orders, err := app.NewOrderService(repos, store, d.Clock, d.Logger, orderCfg)
	if err != nil {
		return nil, err
	}

	schemaReady, err := migrate.SchemaCheck(migrations.FS, d.Pool)
	if err != nil {
		return nil, err
	}
	readiness := httpapi.NewReadiness(func(ctx context.Context) error {
		if err := schemaReady(ctx); err != nil {
			return err
		}
		// Valkey is a hard dependency only for the redis hold strategy. Otherwise it serves the
		// waiting room and the rate limiter, which degrade on their own (503 / fail open): an
		// outage must not take every replica out of the load balancer.
		if d.Valkey != nil && d.Config.Orders.HoldStrategy == app.StrategyRedis {
			if err := d.Valkey.Ping(ctx).Err(); err != nil {
				return fmt.Errorf("valkey: %w", err)
			}
		}
		return nil
	}, d.Logger)

	// Flash-sale features live in Valkey. Without it the waiting room answers 503 and requests
	// are not rate limited (cmd/api logs a warning).
	var room app.WaitingRoom
	var limiter app.RateLimiter
	if d.Valkey != nil {
		room = valkey.NewWaitingRoom(d.Valkey, d.Config.WaitingRoom.Batch, d.Config.WaitingRoom.Interval)
		if d.Config.RateLimit.Enabled() {
			limiter = valkey.NewRateLimiter(d.Valkey, d.Config.RateLimit.PerSecond, d.Config.RateLimit.Burst, d.Clock.Now)
		}
	}

	reg := d.Registry
	if reg == nil {
		reg = admin.NewRegistry()
	}
	handler := httpapi.New(httpapi.Options{
		Auth:        authSvc,
		Catalog:     app.NewCatalogService(repos, store, d.Clock),
		Orders:      orders,
		Queue:       app.NewQueueService(repos, room, admission, d.Clock),
		Limiter:     limiter,
		Verifier:    tokens,
		Readiness:   readiness,
		Metrics:     httpapi.NewMetrics(reg),
		Clock:       d.Clock,
		Logger:      d.Logger,
		DocsEnabled: d.Config.DocsEnabled,
	})
	return &Server{Handler: handler, Admin: admin.Handler(reg, readiness.Check), Readiness: readiness, Orders: orders, Expirer: app.NewOrderExpirer(store, d.Clock)}, nil
}

// SagaConfig converts the saga configuration.
func SagaConfig(c config.Saga) app.SagaConfig {
	return app.SagaConfig{StepTimeout: c.StepTimeout, MaxAttempts: c.MaxAttempts}
}
