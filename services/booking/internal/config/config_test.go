package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/huydevct/ticket-booking/services/booking/internal/config"
)

const validSecret = "0123456789abcdef0123456789abcdef"

// Not parallel: t.Setenv modifies the process environment.

// setPayment sets the required payment variables.
func setPayment(t *testing.T) {
	t.Helper()
	t.Setenv("PAYMENT_ADDR", "localhost:9090")
	t.Setenv("INTERNAL_AUTH_SECRET", validSecret)
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/db")
	t.Setenv("JWT_SECRET", validSecret)
	setPayment(t)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTP.Addr != ":8000" || cfg.Auth.AccessTokenTTL != 15*time.Minute || cfg.DB.MaxConns != 10 || !cfg.DocsEnabled ||
		cfg.Orders.HoldStrategy != "conditional" || cfg.Orders.HoldTTL != 10*time.Minute ||
		cfg.Payment.Timeout != 8*time.Second || cfg.Payment.MinHoldLeft != 30*time.Second {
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
		{"missing payment address", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "PAYMENT_ADDR": ""}, "PAYMENT_ADDR"},
		{"short internal secret", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "INTERNAL_AUTH_SECRET": "short"}, "INTERNAL_AUTH_SECRET must be at least"},
		{"payment timeout too long", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "PAYMENT_TIMEOUT": "20s"}, "shorter than HTTP_WRITE_TIMEOUT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "")
			t.Setenv("JWT_SECRET", "")
			setPayment(t)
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
	cfg, err := config.LoadWorker()
	if err != nil {
		t.Fatalf("LoadWorker: %v", err)
	}
	if cfg.Interval != 5*time.Second || cfg.BatchSize != 100 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}

	// DATABASE_URL is tagged `unset`: Load removed it from the environment, so set it again.
	t.Setenv("DATABASE_URL", "postgres://localhost/db")
	t.Setenv("WORKER_BATCH_SIZE", "0")
	if _, err := config.LoadWorker(); err == nil || !strings.Contains(err.Error(), "WORKER_BATCH_SIZE") {
		t.Errorf("want batch size error, got %v", err)
	}
}
