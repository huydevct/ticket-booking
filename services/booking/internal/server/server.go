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
	"github.com/redis/go-redis/v9"

	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/authn"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/httpapi"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/valkey"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/config"
)

// Deps are the runtime dependencies of the server.
type Deps struct {
	Config         config.Config
	Pool           *pgxpool.Pool
	Valkey         *redis.Client // nil when VALKEY_URL is not set
	Clock          clock.Clock
	Logger         *slog.Logger
	PasswordParams authn.Argon2idParams
}

// Server is the assembled application.
type Server struct {
	Handler   http.Handler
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

	authSvc, err := app.NewAuthService(repos, store, authn.NewArgon2id(d.PasswordParams), tokens,
		d.Clock, d.Config.Auth.RefreshTokenTTL, d.Logger)
	if err != nil {
		return nil, fmt.Errorf("create auth service: %w", err)
	}

	orderCfg := app.OrderServiceConfig{HoldTTL: d.Config.Orders.HoldTTL, Saga: SagaConfig(d.Config.Saga)}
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

	readiness := httpapi.NewReadiness(func(ctx context.Context) error {
		if err := d.Pool.Ping(ctx); err != nil {
			return fmt.Errorf("postgres: %w", err)
		}
		if d.Valkey != nil {
			if err := d.Valkey.Ping(ctx).Err(); err != nil {
				return fmt.Errorf("valkey: %w", err)
			}
		}
		return nil
	}, d.Logger)

	handler := httpapi.New(httpapi.Options{
		Auth:        authSvc,
		Catalog:     app.NewCatalogService(repos, store, d.Clock),
		Orders:      orders,
		Verifier:    tokens,
		Readiness:   readiness,
		Clock:       d.Clock,
		Logger:      d.Logger,
		DocsEnabled: d.Config.DocsEnabled,
	})
	return &Server{Handler: handler, Readiness: readiness, Orders: orders, Expirer: app.NewOrderExpirer(store, d.Clock)}, nil
}

// SagaConfig converts the saga configuration.
func SagaConfig(c config.Saga) app.SagaConfig {
	return app.SagaConfig{StepTimeout: c.StepTimeout, MaxAttempts: c.MaxAttempts}
}
