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
	Orders      Orders
	Valkey      Valkey
	Payment     Payment
}

// Payment configures the connection to the payment service.
type Payment struct {
	// Addr is the gRPC target, e.g. localhost:9090 or dns:///payment:9090 (Kubernetes headless service).
	Addr string `env:"PAYMENT_ADDR,required,notEmpty"`
	// Timeout bounds one call to the payment service; the deadline is propagated to it.
	// Keep it below HTTP_WRITE_TIMEOUT so the client still gets an answer.
	Timeout time.Duration `env:"PAYMENT_TIMEOUT" envDefault:"8s"`
	// MinHoldLeft: confirm refuses to start a payment when the seat hold ends sooner than this.
	MinHoldLeft time.Duration `env:"PAYMENT_MIN_HOLD_LEFT" envDefault:"30s"`
	// InternalAuthSecret signs the service token sent to the payment service (shared with it).
	InternalAuthSecret string `env:"INTERNAL_AUTH_SECRET,required,notEmpty,unset"`
}

// Orders configures seat holds.
type Orders struct {
	// HoldStrategy selects how concurrent holds on the same seat are serialized:
	// conditional | pessimistic | redis (see ADR-0005).
	HoldStrategy string        `env:"HOLD_STRATEGY"  envDefault:"conditional"`
	HoldTTL      time.Duration `env:"ORDER_HOLD_TTL" envDefault:"10m"`
	// SeatLockTTL bounds how long a crashed client can block seats (redis strategy only).
	SeatLockTTL time.Duration `env:"SEAT_LOCK_TTL" envDefault:"5s"`
}

// Valkey configures the Valkey (Redis-compatible) connection. Optional unless a feature needs it.
type Valkey struct {
	URL string `env:"VALKEY_URL,unset"`
}

// Worker is the configuration of the background worker (cmd/worker).
type Worker struct {
	LogLevel  slog.Level    `env:"LOG_LEVEL"         envDefault:"info"`
	Interval  time.Duration `env:"WORKER_INTERVAL"   envDefault:"5s"`
	BatchSize int           `env:"WORKER_BATCH_SIZE" envDefault:"100"`
	DB        DB
}

// LoadWorker reads and validates the worker configuration.
func LoadWorker() (Worker, error) {
	cfg, err := env.ParseAs[Worker]()
	if err != nil {
		return Worker{}, fmt.Errorf("parse environment: %w", err)
	}
	var errs []error
	if cfg.Interval <= 0 {
		errs = append(errs, errors.New("WORKER_INTERVAL must be positive"))
	}
	if cfg.BatchSize < 1 || cfg.BatchSize > 10_000 {
		errs = append(errs, errors.New("WORKER_BATCH_SIZE must be between 1 and 10000"))
	}
	if cfg.DB.MaxConns < 1 {
		errs = append(errs, errors.New("DATABASE_MAX_CONNS must be at least 1"))
	}
	if err := errors.Join(errs...); err != nil {
		return Worker{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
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
	switch c.Orders.HoldStrategy {
	case "conditional", "pessimistic":
	case "redis":
		if c.Valkey.URL == "" {
			errs = append(errs, errors.New("HOLD_STRATEGY=redis requires VALKEY_URL"))
		}
	default:
		errs = append(errs, errors.New("HOLD_STRATEGY must be one of conditional, pessimistic, redis"))
	}
	if c.Orders.HoldTTL <= 0 || c.Orders.SeatLockTTL <= 0 {
		errs = append(errs, errors.New("ORDER_HOLD_TTL and SEAT_LOCK_TTL must be positive"))
	}
	if len(c.Payment.InternalAuthSecret) < MinJWTSecretLength {
		errs = append(errs, fmt.Errorf("INTERNAL_AUTH_SECRET must be at least %d bytes", MinJWTSecretLength))
	}
	if c.Payment.Timeout <= 0 || c.Payment.MinHoldLeft < 0 {
		errs = append(errs, errors.New("PAYMENT_TIMEOUT must be positive and PAYMENT_MIN_HOLD_LEFT not negative"))
	}
	if c.Payment.Timeout >= c.HTTP.WriteTimeout {
		errs = append(errs, errors.New("PAYMENT_TIMEOUT must be shorter than HTTP_WRITE_TIMEOUT"))
	}
	if c.Payment.MinHoldLeft >= c.Orders.HoldTTL {
		errs = append(errs, errors.New("PAYMENT_MIN_HOLD_LEFT must be shorter than ORDER_HOLD_TTL"))
	}
	return errors.Join(errs...)
}
