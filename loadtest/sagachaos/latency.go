package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// runLatency measures a healthy checkout: the time from confirm (202) until GET /v1/orders/{id}
// says "confirmed" — the saga's way through booking's outbox, Kafka, payment, the bank, payment's
// outbox and Kafka again. Then it lets the system idle and counts the transactions per second it
// still costs PostgreSQL (polling).
func runLatency() error {
	ctx := context.Background()
	if err := portsFree(ctx); err != nil {
		return err
	}
	log.Print("==> creating fresh databases booking_chaos and payment_chaos")
	if err := freshDB(ctx, "booking_chaos", "services/booking/migrations"); err != nil {
		return err
	}
	if err := freshDB(ctx, "payment_chaos", "services/payment/migrations"); err != nil {
		return err
	}
	bdb, err := pgxpool.New(ctx, bookingDB)
	if err != nil {
		return err
	}
	defer bdb.Close()
	const warmup = 5
	seats, err := seed(ctx, bdb, *perWave+warmup)
	if err != nil {
		return err
	}

	p := newProcs()
	defer p.stopAll()
	if err := p.startAll(); err != nil {
		return err
	}
	for _, u := range []string{apiURL + "/readyz", "http://localhost:9093/readyz", "http://localhost:9092/readyz"} {
		if err := waitHTTP(ctx, u, 30*time.Second); err != nil {
			return err
		}
	}
	token, err := buyer("latency@example.com")
	if err != nil {
		return err
	}

	log.Printf("==> %d warm-up checkouts, then %d measured, one after the other (OUTBOX_POLL_INTERVAL=%s)",
		warmup, *perWave, orDash(*outboxPI))
	var took []time.Duration
	for i, seat := range seats {
		d, err := timedCheckout(token, seat, fmt.Sprintf("latency-%d", i))
		if err != nil {
			return err
		}
		if i >= warmup {
			took = append(took, d)
		}
	}
	slices.Sort(took)
	q := func(f float64) time.Duration { return took[int(f*float64(len(took)-1))].Round(time.Millisecond) }
	log.Printf("    confirm → confirmed: p50 %s  p90 %s  p99 %s  max %s", q(0.5), q(0.9), q(0.99), took[len(took)-1].Round(time.Millisecond))

	log.Print("==> idle cost: transactions committed per second while nothing happens (20 s)")
	// An idle backend reports its counters up to ~10 s late (PostgreSQL 15+): wait until the
	// transactions of the checkouts above have all been counted.
	time.Sleep(15 * time.Second)
	before, err := commits(ctx, bdb)
	if err != nil {
		return err
	}
	time.Sleep(20 * time.Second)
	after, err := commits(ctx, bdb)
	if err != nil {
		return err
	}
	log.Printf("    booking_chaos %.1f tx/s, payment_chaos %.1f tx/s", float64(after[0]-before[0])/20, float64(after[1]-before[1])/20)
	return nil
}

// buyer registers and logs in a user.
func buyer(email string) (string, error) {
	creds := map[string]string{"email": email, "password": "latency-passw0rd!"}
	if _, err := post("/v1/auth/register", "", "", creds, http.StatusCreated); err != nil {
		return "", err
	}
	body, err := post("/v1/auth/login", "", "", creds, http.StatusOK)
	if err != nil {
		return "", err
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	return tok.AccessToken, json.Unmarshal(body, &tok)
}

// timedCheckout places and confirms an order, then polls it until it is confirmed.
func timedCheckout(token, seat, key string) (time.Duration, error) {
	var order struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	body, err := post("/v1/orders", token, key, map[string]any{"event_id": eventID, "seat_ids": []string{seat}}, http.StatusCreated)
	if err != nil {
		return 0, err
	}
	if err := json.Unmarshal(body, &order); err != nil {
		return 0, err
	}
	start := time.Now()
	if _, err := post("/v1/orders/"+order.ID+"/confirm", token, "", nil, http.StatusAccepted); err != nil {
		return 0, err
	}
	for {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, apiURL+"/v1/orders/"+order.ID, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		err = json.NewDecoder(resp.Body).Decode(&order)
		_ = resp.Body.Close()
		if err != nil {
			return 0, err
		}
		switch order.Status {
		case "confirmed":
			return time.Since(start), nil
		case "confirming":
		default:
			return 0, fmt.Errorf("order %s ended %s", order.ID, order.Status)
		}
		if time.Since(start) > 30*time.Second {
			return 0, fmt.Errorf("order %s still confirming after 30s", order.ID)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// commits returns the committed transaction counters of both test databases.
func commits(ctx context.Context, db *pgxpool.Pool) ([2]int64, error) {
	var c [2]int64
	err := db.QueryRow(ctx, `
		SELECT (SELECT xact_commit FROM pg_stat_database WHERE datname = 'booking_chaos'),
		       (SELECT xact_commit FROM pg_stat_database WHERE datname = 'payment_chaos')`).Scan(&c[0], &c[1])
	return c, err
}
