package outbox_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/huydevct/ticket-booking/pkg/outbox"
)

// runRelay starts a relay that never polls on its own (PollInterval 1h): only NOTIFY wakes it up.
func runRelay(t *testing.T, p outbox.Producer) {
	t.Helper()
	r, err := outbox.NewRelay(outbox.RelayConfig{Pool: pool, Producer: p, LockID: 42, PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	waitUntil(t, "relay LISTENing", func() bool { return listeners(t) == 1 })
}

func listeners(t *testing.T) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_stat_activity WHERE query = 'LISTEN `+outbox.NotifyChannel+`'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRelayWakesUpOnCommit(t *testing.T) {
	reset(t)
	p := &fakeProducer{}
	runRelay(t, p)

	start := time.Now()
	enqueue(t.Context(), t, outbox.Message{Topic: "t", Key: "k", Type: "x", Payload: []byte("1")})
	waitUntil(t, "message published", func() bool { return len(p.published()) == 1 })
	if took := time.Since(start); took > time.Second {
		t.Fatalf("published after %s: the relay was not woken up by the commit", took)
	}

	// A rolled-back transaction sends no notification (and leaves no row).
	w := outbox.Writer{Source: "test"}
	errRollback := errors.New("rollback")
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if err := w.Enqueue(t.Context(), tx, outbox.Message{Topic: "t", Key: "k", Type: "x", Payload: []byte("2")}); err != nil {
			return err
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(p.published()); n != 1 || unpublished(t) != 0 {
		t.Fatalf("after rollback: published %d, unpublished %d", n, unpublished(t))
	}
}

func TestRelayListensAgainAfterConnectionLoss(t *testing.T) {
	reset(t)
	p := &fakeProducer{}
	runRelay(t, p)

	// The LISTEN session dies (database restart, failover, idle timeout of a proxy…).
	if _, err := pool.Exec(t.Context(),
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query = 'LISTEN `+outbox.NotifyChannel+`'`); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "relay LISTENing again", func() bool { return listeners(t) == 1 })

	for i := range 3 {
		enqueue(t.Context(), t, outbox.Message{Topic: "t", Key: "k", Type: "x", Payload: []byte(strconv.Itoa(i))})
	}
	waitUntil(t, "messages published", func() bool { return len(p.published()) == 3 })
}
