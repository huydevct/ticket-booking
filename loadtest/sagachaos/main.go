// Command sagachaos checks the "done when" of phase 4: kill the payment service in the middle of
// checkouts, bring it back, and the system must settle into a consistent state by itself.
//
// It runs the real binaries (dist/, built by `make build-bin`) against the local stack
// (`make up`, migrations applied for booking and payment):
//
//  1. wipe both databases, seed an event with seats, start mockbank, payment-api,
//     payment-worker, booking-api and booking-worker (short saga timeouts)
//  2. wave 1: users place and confirm orders; kill -9 payment-api and payment-worker right away
//  3. wave 2: more orders are confirmed while payment is down; the sagas time out, re-send,
//     and finally compensate (fail the order, release the seats, request a refund)
//  4. restart payment: it works through the backlog (charges, then refunds)
//  5. wait until every saga has finished, then check the invariants across both databases
//
// With -scenario latency it measures instead (Phase 6, ADR-0016): sequential checkouts against a
// healthy payment service, the time from confirm (202) to "confirmed", and how many transactions per
// second the idle system costs PostgreSQL.
//
// It uses its own databases (booking_chaos, payment_chaos: dropped and re-created on each run, then
// migrated with bin/goose), so your local dev data is left alone. Kafka (Redpanda) is shared with
// the dev stack: stop any locally running booking/payment worker first.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Local dev credentials from compose.yaml and throwaway secrets, not real ones.
//
//nolint:gosec // G101: see above
const (
	adminDB   = "postgres://booking:booking@localhost:5432/postgres?sslmode=disable"
	bookingDB = "postgres://booking:booking@localhost:5432/booking_chaos?sslmode=disable"
	paymentDB = "postgres://booking:booking@localhost:5432/payment_chaos?sslmode=disable"
	apiURL    = "http://localhost:18000"
	jwtSecret = "chaos-only-jwt-secret-0123456789abcdef0123"
	svcSecret = "chaos-only-internal-secret-0123456789abcdef"
	eventID   = "00000000-0000-4000-9000-000000000002"
)

var (
	root     = flag.String("root", ".", "repository root")
	perWave  = flag.Int("orders", 15, "orders per wave")
	downFor  = flag.Duration("down", 5*time.Second, "how long payment stays down")
	stepTime = flag.Duration("step-timeout", 5*time.Second, "SAGA_STEP_TIMEOUT (the saga gives up after 4 steps)")
	settle   = flag.Duration("settle-timeout", 3*time.Minute, "how long to wait for every saga to finish")
	scenario = flag.String("scenario", "chaos", "chaos (kill payment mid-checkout) or latency (measure checkout latency)")
	outboxPI = flag.String("outbox-poll", "", "OUTBOX_POLL_INTERVAL for both workers (default: the services' default; chaos: 100ms)")
)

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime)
	if *scenario == "latency" {
		if err := runLatency(); err != nil {
			log.Printf("FAIL: %v", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		log.Printf("FAIL: %v", err)
		os.Exit(1)
	}
	log.Print("PASS: the system recovered to a consistent state")
}

func run() error {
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
	pdb, err := pgxpool.New(ctx, paymentDB)
	if err != nil {
		return err
	}
	defer pdb.Close()

	log.Print("==> seeding an event with seats")
	seats, err := seed(ctx, bdb, 2**perWave)
	if err != nil {
		return err
	}

	p := newProcs()
	defer p.stopAll()
	if err := p.startAll(); err != nil {
		return err
	}
	if err := waitHTTP(ctx, apiURL+"/readyz", 20*time.Second); err != nil {
		return err
	}
	if err := waitHTTP(ctx, "http://localhost:9093/readyz", 30*time.Second); err != nil {
		return fmt.Errorf("booking worker: %w", err)
	}
	if err := waitHTTP(ctx, "http://localhost:9092/readyz", 30*time.Second); err != nil {
		return fmt.Errorf("payment worker: %w", err)
	}

	patience := *stepTime * 4 // SAGA_MAX_ATTEMPTS=3: three charge attempts, then compensation
	log.Printf("==> payment will be down %s (+ ~10s until Kafka gives its partitions to the new consumer); "+
		"the saga waits %s before compensating", *downFor, patience)
	log.Printf("==> wave 1: %d checkouts, then kill -9 payment (api + worker)", *perWave)
	if err := checkouts(seats[:*perWave], "w1"); err != nil {
		return err
	}
	time.Sleep(time.Second) // some commands handled, some mid-flight
	p.kill("payment-worker")
	p.kill("payment-api")

	log.Printf("==> wave 2: %d checkouts while payment is down for %s", *perWave, *downFor)
	if err := checkouts(seats[*perWave:], "w2"); err != nil {
		return err
	}
	time.Sleep(*downFor)

	log.Print("==> payment is back")
	if err := p.start("payment-api"); err != nil {
		return err
	}
	if err := p.start("payment-worker"); err != nil {
		return err
	}

	log.Printf("==> waiting up to %s for every saga to finish", *settle)
	if err := waitSettled(ctx, bdb, pdb, *settle); err != nil {
		return err
	}
	return verify(ctx, bdb, pdb)
}

// portsFree fails if one of the ports the binaries listen on is taken.
func portsFree(ctx context.Context) error {
	if get(ctx, apiURL+"/healthz") == nil {
		return errors.New("port 18000 is in use")
	}
	for _, port := range []string{"9090", "9091", "9092", "9093", "9095", "9200"} {
		if get(ctx, "http://localhost:"+port+"/healthz") == nil {
			return fmt.Errorf("port %s is in use — stop the running payment/booking processes first", port)
		}
	}
	return nil
}

// ---- processes ----

type procs struct {
	mu      sync.Mutex
	running map[string]*exec.Cmd
	env     map[string][]string
	logDir  string
}

func newProcs() *procs {
	logDir := filepath.Join(*root, "loadtest", "results")
	_ = os.MkdirAll(logDir, 0o750)
	step := stepTime.String()
	booking := []string{"DATABASE_URL=" + bookingDB, "SAGA_STEP_TIMEOUT=" + step, "SAGA_MAX_ATTEMPTS=3", "LOG_LEVEL=info"}
	payment := []string{"DATABASE_URL=" + paymentDB, "BANK_URL=http://localhost:9200", "LOG_LEVEL=info"}
	kafka := []string{"KAFKA_BROKERS=localhost:19092", "KAFKA_CONSUMER_RETRY_DELAY=1s"}
	switch {
	case *outboxPI != "":
		kafka = append(kafka, "OUTBOX_POLL_INTERVAL="+*outboxPI)
	case *scenario == "chaos":
		kafka = append(kafka, "OUTBOX_POLL_INTERVAL=100ms")
	}
	mockbank := []string{
		// 10% of bank calls fail before, 5% after processing; a few hang: unknown outcomes too.
		"MOCKBANK_ADDR=:9200", "MOCKBANK_LATENCY_MAX=100ms", "MOCKBANK_FAIL_BEFORE_RATE=0.10",
		"MOCKBANK_FAIL_AFTER_RATE=0.05", "MOCKBANK_HANG_RATE=0.03", "MOCKBANK_HANG_DURATION=5s", "LOG_LEVEL=warn",
	}
	if *scenario == "latency" { // a healthy, fast bank: what is left is our own latency
		mockbank = []string{
			"MOCKBANK_ADDR=:9200", "MOCKBANK_LATENCY_MIN=10ms", "MOCKBANK_LATENCY_MAX=10ms", "MOCKBANK_FAIL_BEFORE_RATE=0",
			"MOCKBANK_FAIL_AFTER_RATE=0", "MOCKBANK_HANG_RATE=0", "LOG_LEVEL=warn",
		}
	}
	return &procs{
		running: map[string]*exec.Cmd{},
		logDir:  logDir,
		env: map[string][]string{
			"payment-mockbank": mockbank,
			"payment-api": append([]string{
				"INTERNAL_AUTH_SECRET=" + svcSecret, "GRPC_ADDR=:9090", "ADMIN_ADDR=:9091",
				"BANK_ATTEMPT_TIMEOUT=1s",
			}, payment...),
			"payment-worker": append(append([]string{
				"WORKER_ADMIN_ADDR=:9092", "RECONCILE_INTERVAL=2s",
				"RECONCILE_PENDING_GRACE=2s", "RECONCILE_ABANDON_AFTER=10s", "BANK_ATTEMPT_TIMEOUT=1s",
				"PAYMENT_MAX_CALL_DURATION=5s",
			}, payment...), kafka...),
			"booking-api": append([]string{"JWT_SECRET=" + jwtSecret, "HTTP_ADDR=:18000", "DOCS_ENABLED=false"}, booking...),
			"booking-worker": append(append([]string{
				"WORKER_INTERVAL=1s", "WORKER_ADMIN_ADDR=:9093",
				"PAYMENT_ADDR=localhost:9090", "INTERNAL_AUTH_SECRET=" + svcSecret,
			}, booking...), kafka...),
		},
	}
}

func (p *procs) startAll() error {
	for _, name := range []string{"payment-mockbank", "payment-api", "payment-worker", "booking-api", "booking-worker"} {
		if err := p.start(name); err != nil {
			return err
		}
	}
	return nil
}

func (p *procs) start(name string) error {
	bin := filepath.Join(*root, "dist", name)
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("%s not built — run: make build-bin SERVICE=booking && make build-bin SERVICE=payment", bin)
	}
	logFile, err := os.OpenFile(filepath.Join(p.logDir, "chaos-"+name+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	cmd := exec.Command(bin) //nolint:gosec,noctx // our own binaries; the process outlives any context here
	cmd.Env = append(os.Environ(), p.env[name]...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	p.mu.Lock()
	p.running[name] = cmd
	p.mu.Unlock()
	log.Printf("    started %s (pid %d)", name, cmd.Process.Pid)
	return nil
}

// kill stops a process with SIGKILL: no graceful shutdown, in-flight work is lost mid-way.
func (p *procs) kill(name string) {
	p.mu.Lock()
	cmd := p.running[name]
	delete(p.running, name)
	p.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_, _ = cmd.Process.Wait()
	log.Printf("    killed %s (SIGKILL)", name)
}

func (p *procs) stopAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, cmd := range p.running {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _, _ = cmd.Process.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
		}
		delete(p.running, name)
	}
}

// ---- data ----

// freshDB drops and re-creates a database, then applies the service's migrations.
func freshDB(ctx context.Context, name, migrations string) error {
	admin, err := pgxpool.New(ctx, adminDB)
	if err != nil {
		return err
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
		return fmt.Errorf("drop %s: %w", name, err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	goose := exec.Command(filepath.Join(*root, "bin", "goose"), "-dir", filepath.Join(*root, migrations), "up") //nolint:gosec,noctx // our own tool
	goose.Env = append(os.Environ(), "GOOSE_DRIVER=postgres",
		"GOOSE_DBSTRING=postgres://booking:booking@localhost:5432/"+name+"?sslmode=disable")
	if out, err := goose.CombinedOutput(); err != nil {
		return fmt.Errorf("migrate %s (run `make tools` first?): %w\n%s", name, err, out)
	}
	return nil
}

func seed(ctx context.Context, bdb *pgxpool.Pool, n int) ([]string, error) {
	sql, err := os.ReadFile(filepath.Join(*root, "loadtest", "seed.sql"))
	if err != nil {
		return nil, err
	}
	// seed.sql uses psql variables; no seeded users here (they register through the API).
	script := strings.NewReplacer(":users", "0", ":seats", fmt.Sprint(n)).Replace(string(sql))
	script = script[:strings.LastIndex(script, "SELECT (SELECT count(*)")]
	if _, err := bdb.Exec(ctx, script); err != nil {
		return nil, fmt.Errorf("seed: %w", err)
	}
	rows, err := bdb.Query(ctx, `SELECT id::text FROM seats WHERE event_id = $1 ORDER BY row_label, number`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// checkouts registers one buyer per seat, places an order and confirms it, concurrently.
func checkouts(seats []string, wave string) error {
	var wg sync.WaitGroup
	errs := make(chan error, len(seats))
	for i, seat := range seats {
		wg.Go(func() {
			if err := checkout(fmt.Sprintf("chaos-%s-%d@example.com", wave, i), seat); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	return errors.Join(slicesOf(errs)...)
}

func checkout(email, seat string) error {
	creds := map[string]string{"email": email, "password": "chaos-passw0rd!"}
	if _, err := post("/v1/auth/register", "", "", creds, 201); err != nil {
		return err
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	body, err := post("/v1/auth/login", "", "", creds, 200)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return err
	}
	var order struct {
		ID string `json:"id"`
	}
	body, err = post("/v1/orders", tok.AccessToken, email, map[string]any{"event_id": eventID, "seat_ids": []string{seat}}, 201)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, &order); err != nil {
		return err
	}
	_, err = post("/v1/orders/"+order.ID+"/confirm", tok.AccessToken, "", nil, 202)
	return err
}

// post sends a JSON POST to the booking API and checks the status.
func post(path, token, idemKey string, in any, want int) ([]byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, apiURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		return nil, fmt.Errorf("POST %s = %d, want %d: %s", path, resp.StatusCode, want, out)
	}
	return out, nil
}

// waitSettled waits until no saga is active and no payment is pending.
func waitSettled(ctx context.Context, bdb, pdb *pgxpool.Pool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		var active, pending, unpublished int
		if err := bdb.QueryRow(ctx, `SELECT count(*) FROM order_sagas WHERE state IN ('awaiting_payment', 'compensating')`).Scan(&active); err != nil {
			return err
		}
		if err := pdb.QueryRow(ctx, `SELECT count(*) FROM payments WHERE status = 'pending'`).Scan(&pending); err != nil {
			return err
		}
		if err := pdb.QueryRow(ctx, `SELECT (SELECT count(*) FROM outbox_messages WHERE published_at IS NULL)`).Scan(&unpublished); err != nil {
			return err
		}
		state := fmt.Sprintf("active sagas %d, pending payments %d, unpublished payment events %d", active, pending, unpublished)
		if state != last {
			log.Printf("    %s", state)
			last = state
		}
		if active == 0 && pending == 0 && unpublished == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not settled after %s: %s", timeout, state)
		}
		time.Sleep(time.Second)
	}
}

// ---- invariants ----

type orderRow struct{ id, status, reason string }

func verify(ctx context.Context, bdb, pdb *pgxpool.Pool) error {
	orders := map[string]orderRow{}
	rows, err := bdb.Query(ctx, `SELECT id::text, status, coalesce(failure_reason, '') FROM orders`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var o orderRow
		if err := rows.Scan(&o.id, &o.status, &o.reason); err != nil {
			return err
		}
		orders[o.id] = o
	}
	rows.Close()
	payments := map[string]string{} // order id → status
	rows, err = pdb.Query(ctx, `SELECT order_id::text, status FROM payments`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, st string
		if err := rows.Scan(&id, &st); err != nil {
			return err
		}
		payments[id] = st
	}
	rows.Close()

	var problems []string
	count := map[string]int{}
	for _, o := range orders {
		p := payments[o.id]
		count[o.status+" / payment "+orDash(p)]++
		switch o.status {
		case "confirmed":
			if p != "succeeded" {
				problems = append(problems, fmt.Sprintf("order %s confirmed but payment is %q (seat given away for free)", o.id, p))
			}
		case "failed":
			if p == "succeeded" || p == "pending" {
				problems = append(problems, fmt.Sprintf("order %s failed (%s) but payment is %q (customer charged without a ticket)", o.id, o.reason, p))
			}
		default:
			problems = append(problems, fmt.Sprintf("order %s still %s", o.id, o.status))
		}
	}
	for id, st := range payments {
		if _, ok := orders[id]; !ok {
			// Left in Kafka by an earlier run that was killed before committing (shared Redpanda).
			log.Printf("    note: payment for an order of an earlier run %s (%s)", id, st)
		}
	}

	checks := []struct{ what, sql string }{
		{"sold seats without a confirmed order", `SELECT count(*) FROM seats s LEFT JOIN orders o ON o.id = s.order_id WHERE s.status = 'sold' AND o.status IS DISTINCT FROM 'confirmed'`},
		{"seats of confirmed orders not sold", `SELECT count(*) FROM order_items i JOIN orders o ON o.id = i.order_id JOIN seats s ON s.id = i.seat_id WHERE o.status = 'confirmed' AND (s.status <> 'sold' OR s.order_id <> o.id)`},
		{"seats still held by finished orders", `SELECT count(*) FROM seats s JOIN orders o ON o.id = s.order_id WHERE s.status = 'held' AND o.status <> 'pending'`},
		{"unpublished booking commands", `SELECT count(*) FROM outbox_messages WHERE published_at IS NULL`},
	}
	for _, c := range checks {
		var n int
		if err := bdb.QueryRow(ctx, c.sql).Scan(&n); err != nil {
			return fmt.Errorf("%s: %w", c.what, err)
		}
		if n != 0 {
			problems = append(problems, fmt.Sprintf("%s: %d", c.what, n))
		}
	}
	ledger := []struct{ what, sql string }{
		{"unbalanced ledger transactions", `SELECT count(*) FROM (SELECT transaction_id FROM ledger_entries GROUP BY transaction_id HAVING sum(amount) <> 0) t`},
		{"ledger charges without a succeeded/refunded payment", `SELECT count(*) FROM ledger_transactions t JOIN payments p ON p.id = t.payment_id WHERE t.kind = 'charge' AND p.status NOT IN ('succeeded', 'refunded')`},
		{"refunded payments without a ledger refund", `SELECT count(*) FROM payments p WHERE p.status = 'refunded' AND NOT EXISTS (SELECT 1 FROM ledger_transactions t WHERE t.payment_id = p.id AND t.kind = 'refund')`},
	}
	for _, c := range ledger {
		var n int
		if err := pdb.QueryRow(ctx, c.sql).Scan(&n); err != nil {
			return fmt.Errorf("%s: %w", c.what, err)
		}
		if n != 0 {
			problems = append(problems, fmt.Sprintf("%s: %d", c.what, n))
		}
	}

	log.Print("==> outcome (order status / payment status: count)")
	for k, n := range count {
		log.Printf("    %-40s %d", k, n)
	}
	if len(problems) > 0 {
		for _, p := range problems {
			log.Printf("    ✗ %s", p)
		}
		return fmt.Errorf("%d invariant violations", len(problems))
	}
	log.Printf("    ✓ %d orders: confirmed ⇔ paid, failed ⇒ not charged (or refunded), seats and ledger consistent", len(orders))
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func slicesOf(ch <-chan error) []error {
	var out []error
	for err := range ch {
		out = append(out, err)
	}
	return out
}

// get returns nil if url answers with a 2xx status.
func get(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	return nil
}

func waitHTTP(ctx context.Context, url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for get(ctx, url) != nil {
		if time.Now().After(deadline) {
			return fmt.Errorf("%s not ready after %s", url, timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}
