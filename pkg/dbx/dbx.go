// Package dbx holds the PostgreSQL connection settings shared by the services.
package dbx

import (
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Timeouts after which a connection to a database that vanished is given up. Found by deleting the
// PostgreSQL primary pod under load (make k8s-chaos SCENARIO=postgres, Phase 10): when a pod dies,
// its IP disappears and packets to it are dropped — no reset — so with the defaults a connection
// in use hangs until the kernel gives up retransmitting (~15 min, tcp_retries2), and pgxpool's
// liveness ping on acquire hangs with it. The booking worker's outbox relay stalled that way for
// minutes after a failover, while the database was long back.
const (
	// DialTimeout bounds establishing a connection (TCP + TLS + startup).
	DialTimeout = 5 * time.Second
	// UserTimeout (TCP_USER_TIMEOUT, Linux): sent data unacknowledged this long ⇒ the connection is
	// dead. It does not limit slow queries: the server acknowledges the query at once at TCP level.
	UserTimeout = 15 * time.Second
	// PingTimeout: pgxpool pings a connection idle for > 1s before handing it out; a ping without
	// answer after this long destroys the connection and the pool tries another one.
	PingTimeout = 2 * time.Second
)

// keepAlive: an idle connection (a LISTEN session) is probed after 10s of silence, every 5s, and
// declared dead after 3 unanswered probes: ~25s instead of Go's default ~150s.
var keepAlive = net.KeepAliveConfig{Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 3}

// Harden applies the timeouts above to a pool configuration.
func Harden(cfg *pgxpool.Config) {
	timeout := DialTimeout
	if cfg.ConnConfig.ConnectTimeout > 0 { // connect_timeout in the URL wins
		timeout = cfg.ConnConfig.ConnectTimeout
	}
	d := &net.Dialer{Timeout: timeout, KeepAliveConfig: keepAlive, Control: setUserTimeout}
	cfg.ConnConfig.DialFunc = d.DialContext
	cfg.PingTimeout = PingTimeout
}
