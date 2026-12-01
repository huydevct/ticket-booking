// Package server wires adapters and use cases into a ready-to-serve HTTP handler.
// It is shared by cmd/api and the end-to-end tests so both run the exact same wiring.
package server

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/authn"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/httpapi"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/config"
	"github.com/huydevct/ticket-booking/services/booking/internal/platform/clock"
)

// Deps are the runtime dependencies of the server.
type Deps struct {
	Config         config.Config
	Pool           *pgxpool.Pool
	Clock          clock.Clock
	Logger         *slog.Logger
	PasswordParams authn.Argon2idParams
}

// Server is the assembled application.
type Server struct {
	Handler   http.Handler
	Readiness *httpapi.Readiness
}

// New assembles the application.
func New(d Deps) (*Server, error) {
	store := postgres.NewStore(d.Pool)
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

	readiness := httpapi.NewReadiness(d.Pool.Ping, d.Logger)
	handler := httpapi.New(httpapi.Options{
		Auth:        authSvc,
		Catalog:     app.NewCatalogService(repos, store, d.Clock),
		Verifier:    tokens,
		Readiness:   readiness,
		Clock:       d.Clock,
		Logger:      d.Logger,
		DocsEnabled: d.Config.DocsEnabled,
	})
	return &Server{Handler: handler, Readiness: readiness}, nil
}
