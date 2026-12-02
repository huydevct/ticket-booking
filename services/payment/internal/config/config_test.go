package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/huydevct/ticket-booking/services/payment/internal/config"
)

const secret = "0123456789abcdef0123456789abcdef"

// Not parallel: t.Setenv modifies the process environment.

func setRequired(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://localhost/payment")
	t.Setenv("BANK_URL", "http://localhost:9200")
	t.Setenv("INTERNAL_AUTH_SECRET", secret)
}

func TestLoadDefaults(t *testing.T) {
	setRequired(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GRPCAddr != ":9090" || cfg.AdminAddr != ":9091" || cfg.Bank.MaxAttempts != 4 ||
		cfg.Bank.AttemptTimeout != 2*time.Second || len(cfg.Auth.AllowedCallers) != 1 || cfg.Auth.AllowedCallers[0] != "booking" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := map[string]struct {
		env  map[string]string
		want string
	}{
		"missing bank":     {map[string]string{"BANK_URL": ""}, "BANK_URL"},
		"short secret":     {map[string]string{"INTERNAL_AUTH_SECRET": "short"}, "INTERNAL_AUTH_SECRET must be at least"},
		"too many retries": {map[string]string{"BANK_MAX_ATTEMPTS": "50"}, "BANK_MAX_ATTEMPTS"},
		"backoff inverted": {map[string]string{"BANK_BACKOFF_INITIAL": "2s", "BANK_BACKOFF_MAX": "1s"}, "BANK_BACKOFF_MAX"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			setRequired(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if _, err := config.Load(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestLoadWorkerAndMockBank(t *testing.T) {
	setRequired(t)
	t.Setenv("KAFKA_BROKERS", "localhost:19092")
	w, err := config.LoadWorker()
	if err != nil || w.Interval != 30*time.Second || w.AbandonAfter != time.Hour ||
		len(w.Kafka.Brokers) != 1 || w.Kafka.ConsumerMaxAttempts != 5 || w.Outbox.BatchSize != 100 {
		t.Fatalf("LoadWorker = %+v, %v", w, err)
	}
	setRequired(t)
	t.Setenv("RECONCILE_ABANDON_AFTER", "1s")
	if _, err := config.LoadWorker(); err == nil {
		t.Fatal("abandon-after shorter than the grace period accepted")
	}
	setRequired(t)
	t.Setenv("RECONCILE_ABANDON_AFTER", "1h")
	t.Setenv("KAFKA_BROKERS", "")
	if _, err := config.LoadWorker(); err == nil || !strings.Contains(err.Error(), "KAFKA_BROKERS") {
		t.Fatalf("missing brokers: %v", err)
	}

	m, err := config.LoadMockBank()
	if err != nil || m.Faults().FailBeforeRate+m.Faults().FailAfterRate+m.Faults().HangRate != 0.2 {
		t.Fatalf("LoadMockBank = %+v, %v (default failure rate must be 20%%)", m, err)
	}
	t.Setenv("MOCKBANK_FAIL_BEFORE_RATE", "0.95")
	if _, err := config.LoadMockBank(); err == nil {
		t.Fatal("rates above 1 accepted")
	}
}
