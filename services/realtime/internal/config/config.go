// Package config loads the realtime service configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/caarlos0/env/v11"
)

// Config is the realtime service configuration.
type Config struct {
	LogLevel        slog.Level    `env:"LOG_LEVEL"        envDefault:"info"`
	HTTPAddr        string        `env:"HTTP_ADDR"        envDefault:":8085"`
	AdminAddr       string        `env:"ADMIN_ADDR"       envDefault:":9094"`
	ShutdownTimeout time.Duration `env:"SHUTDOWN_TIMEOUT" envDefault:"10s"`
	Kafka           Kafka
	WS              WS
}

// Kafka configures the seat events feed.
type Kafka struct {
	Brokers []string `env:"KAFKA_BROKERS,required,notEmpty" envSeparator:","`
	Topic   string   `env:"SEAT_EVENTS_TOPIC" envDefault:"booking.seat-events"`
}

// WS configures the WebSocket connections.
type WS struct {
	// ClientBuffer: messages queued per client; a client that falls further behind is disconnected.
	ClientBuffer   int           `env:"WS_CLIENT_BUFFER"    envDefault:"64"`
	PingInterval   time.Duration `env:"WS_PING_INTERVAL"    envDefault:"20s"`
	PingTimeout    time.Duration `env:"WS_PING_TIMEOUT"     envDefault:"10s"`
	WriteTimeout   time.Duration `env:"WS_WRITE_TIMEOUT"    envDefault:"5s"`
	MaxConnections int           `env:"WS_MAX_CONNECTIONS"  envDefault:"10000"`
	// AllowedOrigins: browser origins (host patterns, e.g. "tickets.example.com,*.example.com")
	// allowed to connect besides the service's own origin. Clients without Origin (not browsers)
	// are always allowed.
	AllowedOrigins []string `env:"WS_ALLOWED_ORIGINS" envSeparator:","`
}

// Load reads and validates the configuration.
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
	if c.WS.ClientBuffer < 1 {
		errs = append(errs, errors.New("WS_CLIENT_BUFFER must be at least 1"))
	}
	if c.WS.PingInterval <= 0 || c.WS.PingTimeout <= 0 || c.WS.WriteTimeout <= 0 {
		errs = append(errs, errors.New("WS_PING_INTERVAL, WS_PING_TIMEOUT and WS_WRITE_TIMEOUT must be positive"))
	}
	if c.WS.PingTimeout >= c.WS.PingInterval {
		errs = append(errs, errors.New("WS_PING_TIMEOUT must be shorter than WS_PING_INTERVAL"))
	}
	if c.WS.MaxConnections < 1 {
		errs = append(errs, errors.New("WS_MAX_CONNECTIONS must be at least 1"))
	}
	if c.ShutdownTimeout <= 0 {
		errs = append(errs, errors.New("SHUTDOWN_TIMEOUT must be positive"))
	}
	return errors.Join(errs...)
}
