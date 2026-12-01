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
	if cfg.HTTP.Addr != ":8000" || cfg.Auth.AccessTokenTTL != 15*time.Minute || cfg.DB.MaxConns != 10 || !cfg.DocsEnabled {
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
		{"access ttl longer than refresh", map[string]string{"DATABASE_URL": "x", "JWT_SECRET": validSecret, "ACCESS_TOKEN_TTL": "2h", "REFRESH_TOKEN_TTL": "1h"}, "shorter than"},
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
