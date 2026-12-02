package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/huydevct/ticket-booking/services/booking/internal/config"
)

const validSecret = "0123456789abcdef0123456789abcdef"

// Not parallel: t.Setenv modifies the process environment.

func TestLoadDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/db")
	t.Setenv("JWT_SECRET", validSecret)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTP.Addr != ":8000" || cfg.HTTP.AdminAddr != ":9095" || cfg.Auth.AccessTokenTTL != 15*time.Minute || cfg.DB.MaxConns != 10 || !cfg.DocsEnabled ||
		cfg.Orders.HoldStrategy != "conditional" || cfg.Orders.HoldTTL != 10*time.Minute ||
		cfg.Saga.StepTimeout != 30*time.Second || cfg.Saga.MaxAttempts != 3 ||
		cfg.WaitingRoom.Batch != 50 || cfg.WaitingRoom.Interval != time.Second || cfg.WaitingRoom.AdmissionTTL != 10*time.Minute ||
		cfg.RateLimit.PerSecond != 2 || cfg.RateLimit.Burst != 10 || !cfg.RateLimit.Enabled() {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"missing database url", map[string]string{"JWT_SECRET": validSecret}, "DATABASE_URL"},
		{"missing secret", map[string]string{"DATABASE_URL": "x"}, "JWT_SECRET"},
		{"short secret", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": "short"}, "at least 32 bytes"},
		{"bad duration", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "ACCESS_TOKEN_TTL": "soon"}, "invalid duration"},
		{"unknown hold strategy", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "HOLD_STRATEGY": "optimistic"}, "HOLD_STRATEGY must be one of"},
		{"redis needs valkey", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "HOLD_STRATEGY": "redis"}, "requires VALKEY_URL"},
		{"access ttl longer than refresh", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "ACCESS_TOKEN_TTL": "2h", "REFRESH_TOKEN_TTL": "1h"}, "shorter than"},
		{"saga without attempts", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "SAGA_MAX_ATTEMPTS": "0"}, "SAGA_MAX_ATTEMPTS"},
		{"waiting room without batch", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "WAITING_ROOM_BATCH": "0"}, "WAITING_ROOM_BATCH"},
		{"rate limit without rate", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "RATE_LIMIT_PER_SECOND": "0"}, "RATE_LIMIT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "")
			t.Setenv("JWT_SECRET", "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			_, err := config.Load()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadWorker(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/db")
	t.Setenv("KAFKA_BROKERS", "localhost:19092,localhost:29092")
	cfg, err := config.LoadWorker()
	if err != nil {
		t.Fatalf("LoadWorker: %v", err)
	}
	if cfg.Interval != 5*time.Second || cfg.BatchSize != 100 || len(cfg.Kafka.Brokers) != 2 ||
		cfg.Kafka.ConsumerMaxAttempts != 5 || cfg.Outbox.PollInterval != time.Second ||
		cfg.Saga.StepTimeout != 30*time.Second || cfg.Payment.Addr != "" || cfg.AdminAddr != ":9093" {
		t.Errorf("unexpected defaults: %+v", cfg)
	}

	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"batch size", map[string]string{"WORKER_BATCH_SIZE": "0"}, "WORKER_BATCH_SIZE"},
		{"no brokers", map[string]string{"KAFKA_BROKERS": ""}, "KAFKA_BROKERS"},
		{"payment address needs a secret", map[string]string{"PAYMENT_ADDR": "localhost:9090"}, "INTERNAL_AUTH_SECRET"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// DATABASE_URL is tagged `unset`: Load removed it from the environment, so set it again.
			t.Setenv("DATABASE_URL", "postgres://localhost/db")
			t.Setenv("INTERNAL_AUTH_SECRET", "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if _, err := config.LoadWorker(); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
}
