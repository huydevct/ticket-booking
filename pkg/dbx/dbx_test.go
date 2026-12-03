package dbx

import (
	"net"
	"runtime"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sys/unix"
)

func TestHarden(t *testing.T) {
	t.Parallel()
	cfg, err := pgxpool.ParseConfig("postgres://u:p@localhost:5432/db")
	if err != nil {
		t.Fatal(err)
	}
	Harden(cfg)
	if cfg.PingTimeout != PingTimeout {
		t.Errorf("PingTimeout = %s, want %s", cfg.PingTimeout, PingTimeout)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := cfg.ConnConfig.DialFunc(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if runtime.GOOS != "linux" {
		return
	}
	tc, ok := c.(*net.TCPConn)
	if !ok {
		t.Fatalf("DialFunc returned %T, want *net.TCPConn", c)
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var got int
	var gerr error
	if err := raw.Control(func(fd uintptr) {
		got, gerr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT) //nolint:gosec // fd fits in an int
	}); err != nil || gerr != nil {
		t.Fatal(err, gerr)
	}
	if got != int(UserTimeout.Milliseconds()) {
		t.Errorf("TCP_USER_TIMEOUT = %dms, want %dms", got, UserTimeout.Milliseconds())
	}
}

func TestHardenKeepsConnectTimeout(t *testing.T) {
	t.Parallel()
	cfg, err := pgxpool.ParseConfig("postgres://u:p@localhost:5432/db?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	Harden(cfg)
	if cfg.ConnConfig.ConnectTimeout.Seconds() != 1 {
		t.Errorf("ConnectTimeout = %s", cfg.ConnConfig.ConnectTimeout)
	}
}
