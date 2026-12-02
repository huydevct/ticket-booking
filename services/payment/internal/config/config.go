// Package config loads the payment service configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/caarlos0/env/v11"

	"github.com/huydevct/ticket-booking/pkg/svcauth"
	"github.com/huydevct/ticket-booking/services/payment/internal/mockbank"
)

// DB configures PostgreSQL.
type DB struct {
	URL      string `env:"DATABASE_URL,required,notEmpty,unset"`
	MaxConns int32  `env:"DATABASE_MAX_CONNS" envDefault:"10"`
}

// Bank configures the bank client: timeouts, retries and the circuit breaker.
type Bank struct {
	URL                string        `env:"BANK_URL,required,notEmpty"`
	AttemptTimeout     time.Duration `env:"BANK_ATTEMPT_TIMEOUT"      envDefault:"2s"`
	MaxAttempts        int           `env:"BANK_MAX_ATTEMPTS"         envDefault:"4"`
	BackoffInitial     time.Duration `env:"BANK_BACKOFF_INITIAL"      envDefault:"100ms"`
	BackoffMax         time.Duration `env:"BANK_BACKOFF_MAX"          envDefault:"1s"`
	BreakerThreshold   int           `env:"BANK_BREAKER_THRESHOLD"    envDefault:"5"`
	BreakerOpenTimeout time.Duration `env:"BANK_BREAKER_OPEN_TIMEOUT" envDefault:"10s"`
}

func (b Bank) validate() []error {
	var errs []error
	if b.AttemptTimeout <= 0 || b.BackoffInitial <= 0 || b.BackoffMax < b.BackoffInitial || b.BreakerOpenTimeout <= 0 {
		errs = append(errs, errors.New("bank timeouts must be positive and BANK_BACKOFF_MAX >= BANK_BACKOFF_INITIAL"))
	}
	if b.MaxAttempts < 1 || b.MaxAttempts > 10 {
		errs = append(errs, errors.New("BANK_MAX_ATTEMPTS must be between 1 and 10"))
	}
	if b.BreakerThreshold < 1 {
		errs = append(errs, errors.New("BANK_BREAKER_THRESHOLD must be at least 1"))
	}
	return errs
}

// Config is the configuration of the payment API (cmd/api).
type Config struct {
	LogLevel  slog.Level `env:"LOG_LEVEL"       envDefault:"info"`
	GRPCAddr  string     `env:"GRPC_ADDR"       envDefault:":9090"`
	AdminAddr string     `env:"ADMIN_ADDR"      envDefault:":9091"` // /metrics, /healthz
	// Reflection lets grpcurl / Postman discover the API. Handy locally; usually off in production.
	Reflection bool `env:"GRPC_REFLECTION" envDefault:"false"`
	// MaxCallDuration caps one Charge/Refund call if the caller sent a longer (or no) deadline.
	MaxCallDuration time.Duration `env:"PAYMENT_MAX_CALL_DURATION" envDefault:"10s"`
	ShutdownDelay   time.Duration `env:"SHUTDOWN_DELAY"            envDefault:"0s"`
	ShutdownTimeout time.Duration `env:"SHUTDOWN_TIMEOUT"          envDefault:"20s"`
	Auth            Auth
	DB              DB
	Bank            Bank
}

// Auth configures service-to-service authentication.
type Auth struct {
	Secret         string   `env:"INTERNAL_AUTH_SECRET,required,notEmpty,unset"`
	AllowedCallers []string `env:"ALLOWED_CALLERS" envDefault:"booking" envSeparator:","`
}

// Load reads and validates the API configuration.
func Load() (Config, error) {
	cfg, err := env.ParseAs[Config]()
	if err != nil {
		return Config{}, fmt.Errorf("parse environment: %w", err)
	}
	var errs []error
	if len(cfg.Auth.Secret) < svcauth.MinSecretLength {
		errs = append(errs, fmt.Errorf("INTERNAL_AUTH_SECRET must be at least %d bytes", svcauth.MinSecretLength))
	}
	if len(cfg.Auth.AllowedCallers) == 0 {
		errs = append(errs, errors.New("ALLOWED_CALLERS must name at least one service"))
	}
	if cfg.MaxCallDuration <= 0 {
		errs = append(errs, errors.New("PAYMENT_MAX_CALL_DURATION must be positive"))
	}
	if cfg.DB.MaxConns < 1 {
		errs = append(errs, errors.New("DATABASE_MAX_CONNS must be at least 1"))
	}
	errs = append(errs, cfg.Bank.validate()...)
	if err := errors.Join(errs...); err != nil {
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

// Kafka configures the Kafka client of the worker.
type Kafka struct {
	Brokers []string `env:"KAFKA_BROKERS,required,notEmpty" envSeparator:","`
	// Partitions is used when the worker creates missing topics.
	Partitions int32 `env:"KAFKA_TOPIC_PARTITIONS" envDefault:"3"`
	// ConsumerMaxAttempts: deliveries of a failing command (first + retries) before the DLQ.
	ConsumerMaxAttempts int `env:"KAFKA_CONSUMER_MAX_ATTEMPTS" envDefault:"5"`
	// ConsumerRetryDelay: how long a failed command waits in the retry topic.
	ConsumerRetryDelay time.Duration `env:"KAFKA_CONSUMER_RETRY_DELAY" envDefault:"5s"`
}

// Outbox configures the outbox relay.
type Outbox struct {
	PollInterval time.Duration `env:"OUTBOX_POLL_INTERVAL" envDefault:"1s"` // safety net: the relay wakes on NOTIFY
	BatchSize    int           `env:"OUTBOX_BATCH_SIZE"    envDefault:"100"`
}

// Worker is the configuration of the worker (cmd/worker): reconciliation, outbox relay and the
// consumer of booking's commands.
type Worker struct {
	LogLevel     slog.Level    `env:"LOG_LEVEL"                 envDefault:"info"`
	AdminAddr    string        `env:"WORKER_ADMIN_ADDR"         envDefault:":9092"`
	Interval     time.Duration `env:"RECONCILE_INTERVAL"        envDefault:"30s"`
	PendingGrace time.Duration `env:"RECONCILE_PENDING_GRACE"   envDefault:"30s"`
	AbandonAfter time.Duration `env:"RECONCILE_ABANDON_AFTER"   envDefault:"1h"`
	Window       time.Duration `env:"RECONCILE_WINDOW"          envDefault:"24h"`
	BatchSize    int           `env:"RECONCILE_BATCH_SIZE"      envDefault:"100"`
	// MaxCallDuration caps one command's bank call (like PAYMENT_MAX_CALL_DURATION of the API).
	MaxCallDuration time.Duration `env:"PAYMENT_MAX_CALL_DURATION" envDefault:"10s"`
	DB              DB
	Bank            Bank
	Kafka           Kafka
	Outbox          Outbox
}

// LoadWorker reads and validates the worker configuration.
func LoadWorker() (Worker, error) {
	cfg, err := env.ParseAs[Worker]()
	if err != nil {
		return Worker{}, fmt.Errorf("parse environment: %w", err)
	}
	var errs []error
	if cfg.Interval <= 0 || cfg.PendingGrace <= 0 || cfg.Window <= 0 {
		errs = append(errs, errors.New("RECONCILE_INTERVAL, RECONCILE_PENDING_GRACE and RECONCILE_WINDOW must be positive"))
	}
	if cfg.AbandonAfter < cfg.PendingGrace {
		errs = append(errs, errors.New("RECONCILE_ABANDON_AFTER must be >= RECONCILE_PENDING_GRACE"))
	}
	if cfg.BatchSize < 1 || cfg.BatchSize > 10_000 {
		errs = append(errs, errors.New("RECONCILE_BATCH_SIZE must be between 1 and 10000"))
	}
	if cfg.DB.MaxConns < 1 {
		errs = append(errs, errors.New("DATABASE_MAX_CONNS must be at least 1"))
	}
	errs = append(errs, cfg.Bank.validate()...)
	if cfg.MaxCallDuration <= 0 {
		errs = append(errs, errors.New("PAYMENT_MAX_CALL_DURATION must be positive"))
	}
	if cfg.Kafka.Partitions < 1 || cfg.Kafka.ConsumerMaxAttempts < 1 || cfg.Kafka.ConsumerRetryDelay <= 0 {
		errs = append(errs, errors.New("KAFKA_TOPIC_PARTITIONS and KAFKA_CONSUMER_MAX_ATTEMPTS must be >= 1, KAFKA_CONSUMER_RETRY_DELAY positive"))
	}
	if cfg.Outbox.PollInterval <= 0 || cfg.Outbox.BatchSize < 1 || cfg.Outbox.BatchSize > 10_000 {
		errs = append(errs, errors.New("OUTBOX_POLL_INTERVAL must be positive and OUTBOX_BATCH_SIZE between 1 and 10000"))
	}
	if err := errors.Join(errs...); err != nil {
		return Worker{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

// MockBank is the configuration of the mock bank (cmd/mockbank).
type MockBank struct {
	LogLevel       slog.Level    `env:"LOG_LEVEL"                 envDefault:"info"`
	Addr           string        `env:"MOCKBANK_ADDR"             envDefault:":9200"`
	LatencyMin     time.Duration `env:"MOCKBANK_LATENCY_MIN"      envDefault:"20ms"`
	LatencyMax     time.Duration `env:"MOCKBANK_LATENCY_MAX"      envDefault:"300ms"`
	FailBeforeRate float64       `env:"MOCKBANK_FAIL_BEFORE_RATE" envDefault:"0.10"`
	FailAfterRate  float64       `env:"MOCKBANK_FAIL_AFTER_RATE"  envDefault:"0.05"`
	HangRate       float64       `env:"MOCKBANK_HANG_RATE"        envDefault:"0.05"`
	HangDuration   time.Duration `env:"MOCKBANK_HANG_DURATION"    envDefault:"30s"`
	DeclineAbove   int64         `env:"MOCKBANK_DECLINE_ABOVE"    envDefault:"50000000"`
}

// Faults converts the configuration to mock bank faults.
func (m MockBank) Faults() mockbank.Faults {
	return mockbank.Faults{
		LatencyMin: mockbank.Duration(m.LatencyMin), LatencyMax: mockbank.Duration(m.LatencyMax),
		FailBeforeRate: m.FailBeforeRate, FailAfterRate: m.FailAfterRate, HangRate: m.HangRate,
		HangDuration: mockbank.Duration(m.HangDuration), DeclineAbove: m.DeclineAbove,
	}
}

// LoadMockBank reads and validates the mock bank configuration.
func LoadMockBank() (MockBank, error) {
	cfg, err := env.ParseAs[MockBank]()
	if err != nil {
		return MockBank{}, fmt.Errorf("parse environment: %w", err)
	}
	if err := cfg.Faults().Validate(); err != nil {
		return MockBank{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}
