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
	Saga        Saga
	WaitingRoom WaitingRoom
	RateLimit   RateLimit
}

// WaitingRoom configures the waiting rooms of flash-sale events (ADR-0014). Needs VALKEY_URL;
// without it, joining a queue answers 503.
type WaitingRoom struct {
	// Batch users are admitted every Interval (default: 50 per second).
	Batch    int           `env:"WAITING_ROOM_BATCH"    envDefault:"50"`
	Interval time.Duration `env:"WAITING_ROOM_INTERVAL" envDefault:"1s"`
	// AdmissionTTL: how long an admission token is valid (the client asks the queue for a fresh one).
	AdmissionTTL time.Duration `env:"ADMISSION_TOKEN_TTL" envDefault:"10m"`
}

func (w WaitingRoom) validate() []error {
	var errs []error
	if w.Batch < 1 || w.Interval <= 0 {
		errs = append(errs, errors.New("WAITING_ROOM_BATCH must be at least 1 and WAITING_ROOM_INTERVAL positive"))
	}
	if w.AdmissionTTL <= 0 {
		errs = append(errs, errors.New("ADMISSION_TOKEN_TTL must be positive"))
	}
	return errs
}

// RateLimit configures the per-user token bucket on the buyer write endpoints (place order,
// confirm, cancel, join queue). Needs VALKEY_URL; RATE_LIMIT_BURST=0 disables it.
type RateLimit struct {
	PerSecond float64 `env:"RATE_LIMIT_PER_SECOND" envDefault:"2"`
	Burst     int     `env:"RATE_LIMIT_BURST"      envDefault:"10"`
}

// Enabled reports whether requests are rate limited.
func (r RateLimit) Enabled() bool { return r.Burst > 0 }

func (r RateLimit) validate() []error {
	if r.Burst < 0 || (r.Burst > 0 && r.PerSecond <= 0) {
		return []error{errors.New("RATE_LIMIT_BURST must be >= 0 and RATE_LIMIT_PER_SECOND positive")}
	}
	return nil
}

// Saga configures the checkout saga (read by both the API, which starts it, and the worker).
type Saga struct {
	// StepTimeout: how long a step waits for payment's answer before the worker acts on it.
	StepTimeout time.Duration `env:"SAGA_STEP_TIMEOUT" envDefault:"30s"`
	// MaxAttempts: how many times the charge is requested before the saga compensates.
	MaxAttempts int `env:"SAGA_MAX_ATTEMPTS" envDefault:"3"`
}

func (s Saga) validate() []error {
	var errs []error
	if s.StepTimeout <= 0 {
		errs = append(errs, errors.New("SAGA_STEP_TIMEOUT must be positive"))
	}
	if s.MaxAttempts < 1 || s.MaxAttempts > 20 {
		errs = append(errs, errors.New("SAGA_MAX_ATTEMPTS must be between 1 and 20"))
	}
	return errs
}

// Kafka configures the connection to Kafka (Redpanda).
type Kafka struct {
	Brokers []string `env:"KAFKA_BROKERS,required,notEmpty" envSeparator:","`
	// Partitions is used when the worker creates missing topics.
	Partitions int32 `env:"KAFKA_TOPIC_PARTITIONS" envDefault:"3"`
	// ConsumerMaxAttempts: deliveries of a failing message (first + retries) before the DLQ.
	ConsumerMaxAttempts int `env:"KAFKA_CONSUMER_MAX_ATTEMPTS" envDefault:"5"`
	// ConsumerRetryDelay: how long a failed message waits in the retry topic.
	ConsumerRetryDelay time.Duration `env:"KAFKA_CONSUMER_RETRY_DELAY" envDefault:"5s"`
}

// Outbox configures the outbox relay.
type Outbox struct {
	PollInterval time.Duration `env:"OUTBOX_POLL_INTERVAL" envDefault:"1s"` // safety net: the relay wakes on NOTIFY
	BatchSize    int           `env:"OUTBOX_BATCH_SIZE"    envDefault:"100"`
}

// PaymentQuery configures the (optional) gRPC connection the saga uses to ask payment about a
// payment whose answer is late. Without it, a timed-out step simply re-sends its command.
type PaymentQuery struct {
	Addr string `env:"PAYMENT_ADDR"`
	// InternalAuthSecret signs the service token sent to the payment service (shared with it).
	InternalAuthSecret string `env:"INTERNAL_AUTH_SECRET,unset"`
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
	AdminAddr string        `env:"WORKER_ADMIN_ADDR" envDefault:":9093"` // /metrics, /healthz, /readyz
	Interval  time.Duration `env:"WORKER_INTERVAL"   envDefault:"5s"`
	BatchSize int           `env:"WORKER_BATCH_SIZE" envDefault:"100"`
	DB        DB
	Saga      Saga
	Kafka     Kafka
	Outbox    Outbox
	Payment   PaymentQuery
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
	errs = append(errs, cfg.Saga.validate()...)
	if cfg.Kafka.Partitions < 1 || cfg.Kafka.ConsumerMaxAttempts < 1 || cfg.Kafka.ConsumerRetryDelay <= 0 {
		errs = append(errs, errors.New("KAFKA_TOPIC_PARTITIONS and KAFKA_CONSUMER_MAX_ATTEMPTS must be >= 1, KAFKA_CONSUMER_RETRY_DELAY positive"))
	}
	if cfg.Outbox.PollInterval <= 0 || cfg.Outbox.BatchSize < 1 || cfg.Outbox.BatchSize > 10_000 {
		errs = append(errs, errors.New("OUTBOX_POLL_INTERVAL must be positive and OUTBOX_BATCH_SIZE between 1 and 10000"))
	}
	if cfg.Payment.Addr != "" && len(cfg.Payment.InternalAuthSecret) < MinJWTSecretLength {
		errs = append(errs, fmt.Errorf("PAYMENT_ADDR needs INTERNAL_AUTH_SECRET of at least %d bytes", MinJWTSecretLength))
	}
	if err := errors.Join(errs...); err != nil {
		return Worker{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

// HTTP configures the HTTP server.
type HTTP struct {
	Addr string `env:"HTTP_ADDR"                envDefault:":8000"`
	// AdminAddr serves /metrics, /healthz, /readyz and /debug/pprof — internal only, never public.
	AdminAddr         string        `env:"ADMIN_ADDR"               envDefault:":9095"`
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
	// Password hashing (argon2id, 19 MiB each): at most HashConcurrency at once per process, a request
	// waits up to HashMaxWait for a slot, then gets 503. Size it to the memory limit of the pod.
	HashConcurrency int           `env:"PASSWORD_HASH_CONCURRENCY" envDefault:"4"`
	HashMaxWait     time.Duration `env:"PASSWORD_HASH_MAX_WAIT"    envDefault:"3s"`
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
	if c.Auth.HashConcurrency < 1 || c.Auth.HashMaxWait <= 0 {
		errs = append(errs, errors.New("PASSWORD_HASH_CONCURRENCY must be at least 1 and PASSWORD_HASH_MAX_WAIT positive"))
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
	errs = append(errs, c.Saga.validate()...)
	errs = append(errs, c.WaitingRoom.validate()...)
	errs = append(errs, c.RateLimit.validate()...)
	return errors.Join(errs...)
}
