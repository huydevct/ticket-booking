package migrate

import (
	"testing"
	"testing/fstest"
)

func TestLatest(t *testing.T) {
	fsys := fstest.MapFS{
		"00001_create_users.sql":   {},
		"00012_add_index.sql":      {},
		"00003_create_orders.sql":  {},
		"embed.go":                 {},
		"README_not_migration.sql": {},
	}
	got, err := Latest(fsys)
	if err != nil || got != 12 {
		t.Fatalf("Latest = %d, %v; want 12", got, err)
	}
	if _, err := Latest(fstest.MapFS{}); err == nil {
		t.Fatal("Latest of an empty FS: want error")
	}
}
