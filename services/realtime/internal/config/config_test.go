package config_test

import (
	"testing"
	"time"

	"github.com/huydevct/ticket-booking/services/realtime/internal/config"
)

func TestLoadDefaults(t *testing.T) {
	t.Setenv("KAFKA_BROKERS", "a:9092,b:9092")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Kafka.Brokers) != 2 || cfg.Kafka.Topic != "booking.seat-events" || cfg.HTTPAddr != ":8085" ||
		cfg.WS.ClientBuffer != 64 || cfg.WS.PingInterval != 20*time.Second || cfg.WS.MaxConnections != 10000 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadErrors(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"no brokers":               {},
		"zero buffer":              {"KAFKA_BROKERS": "a:9092", "WS_CLIENT_BUFFER": "0"},
		"ping timeout >= interval": {"KAFKA_BROKERS": "a:9092", "WS_PING_INTERVAL": "5s", "WS_PING_TIMEOUT": "5s"},
		"no connections":           {"KAFKA_BROKERS": "a:9092", "WS_MAX_CONNECTIONS": "0"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := config.Load(); err == nil {
				t.Error("want an error")
			}
		})
	}
}
