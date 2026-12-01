// Package config loads the service configuration from environment variables (12-factor).
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/caarlos0/env/v11"
)

// Config is the complete service configuration.
type Config struct {
	LogLevel    slog.Level `env:"LOG_LEVEL"    envDefault:"info"`
	DocsEnabled bool       `env:"DOCS_ENABLED" envDefault:"true"`
	HTTP        HTTP
	DB          DB
	Auth        Auth
}

// HTTP configures the HTTP server.
type HTTP struct {
	Addr              string        `env:"HTTP_ADDR"                envDefault:":8000"`
	ReadHeaderTimeout time.Duration `env:"HTTP_READ_HEADER_TIMEOUT" envDefault:"5s"`
	ReadTimeout       time.Duration `env:"HTTP_READ_TIMEOUT"        envDefault:"15s"`
	WriteTimeout      time.Duration `env:"HTTP_WRITE_TIMEOUT"       envDefault:"15s"`
	IdleTimeout       time.Duration `env:"HTTP_IDLE_TIMEOUT"        envDefault:"60s"`
	// ShutdownDelay keeps serving after SIGTERM while /readyz already reports 503,
	// giving load balancers time to stop routing new requests (useful on Kubernetes).
	ShutdownDelay   time.Duration `env:"HTTP_SHUTDOWN_DELAY"   envDefault:"0s"`
	ShutdownTimeout time.Duration `env:"HTTP_SHUTDOWN_TIMEOUT" envDefault:"20s"`
}

// DB configures PostgreSQL.
type DB struct {
	URL      string `env:"DATABASE_URL,required,notEmpty,unset"`
	MaxConns int32  `env:"DATABASE_MAX_CONNS" envDefault:"10"`
}

// Auth configures authentication.
type Auth struct {
	JWTSecret       string        `env:"JWT_SECRET,required,notEmpty,unset"`
	JWTIssuer       string        `env:"JWT_ISSUER"        envDefault:"ticket-booking"`
	JWTAudience     string        `env:"JWT_AUDIENCE"      envDefault:"ticket-booking-api"`
	AccessTokenTTL  time.Duration `env:"ACCESS_TOKEN_TTL"  envDefault:"15m"`
	RefreshTokenTTL time.Duration `env:"REFRESH_TOKEN_TTL" envDefault:"720h"`
}

// MinJWTSecretLength is the minimum HMAC key size for HS256 (RFC 7518 §3.2).
const MinJWTSecretLength = 32

// Load reads and validates the configuration. It fails fast on missing or invalid values
// so a misconfigured instance never starts serving.
func Load() (Config, error) {
	cfg, err := env.ParseAs[Config]()
	if err != nil {
		return Config{}, fmt.Errorf("parse environment: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

func (c Config) validate() error {
	var errs []error
	if len(c.Auth.JWTSecret) < MinJWTSecretLength {
		errs = append(errs, fmt.Errorf("JWT_SECRET must be at least %d bytes", MinJWTSecretLength))
	}
	if c.Auth.AccessTokenTTL <= 0 || c.Auth.RefreshTokenTTL <= 0 {
		errs = append(errs, errors.New("ACCESS_TOKEN_TTL and REFRESH_TOKEN_TTL must be positive"))
	}
	if c.Auth.AccessTokenTTL >= c.Auth.RefreshTokenTTL {
		errs = append(errs, errors.New("ACCESS_TOKEN_TTL must be shorter than REFRESH_TOKEN_TTL"))
	}
	if c.DB.MaxConns < 1 {
		errs = append(errs, errors.New("DATABASE_MAX_CONNS must be at least 1"))
	}
	return errors.Join(errs...)
}
