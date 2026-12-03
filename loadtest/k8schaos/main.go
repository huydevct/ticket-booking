// Command k8schaos breaks things inside a running Kubernetes deployment of the system (kind or
// production) while traffic flows through the public API, and checks what users saw and that the
// data is still consistent afterwards.
//
//	make k8s-chaos SCENARIO=payment                      # kind-ticket-booking, http://localhost:30080
//	make k8s-chaos SCENARIO=postgres CONTEXT=k3s-home API=https://api.example.org
//
// Scenarios:
//
//	payment   checkouts in two waves; right after the first, every payment-api and payment-worker pod
//	          is deleted without grace (like a node crash). Kubernetes starts new pods; the sagas must
//	          finish by themselves: confirmed ⇔ paid, failed ⇒ not charged or refunded.
//	postgres  steady writes (place + cancel an order, retried with the same Idempotency-Key) and reads;
//	          the PostgreSQL primary pod is deleted without grace. Measures how long users get errors,
//	          then checks that every write the API acknowledged is in the database.
//
// It does not reset anything: setup registers its own users and creates its own event (through the API;
// one SQL UPDATE makes the setup user an admin), and every check is limited to that event. PostgreSQL is
// queried with `kubectl exec … psql` in the primary pod, so no database password or port-forward is needed.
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	apiURL      = flag.String("api", "http://localhost:30080", "booking API base URL")
	kubeContext = flag.String("context", "kind-ticket-booking", "kubectl context")
	kubectlBin  = flag.String("kubectl", "kubectl", "kubectl binary")
	appNS       = flag.String("namespace", "ticket-booking", "namespace of the services")
	dataNS      = flag.String("data-namespace", "ticket-booking-data", "namespace of the CloudNativePG cluster pg")
	scenario    = flag.String("scenario", "payment", "payment or postgres")
	orders      = flag.Int("orders", 20, "payment: checkouts per wave")
	down        = flag.Duration("down", 0, "payment: also keep payment scaled to 0 this long (local clusters only: Argo CD would undo it)")
	settle      = flag.Duration("settle-timeout", 5*time.Minute, "payment: how long to wait for every saga to finish")
	writers     = flag.Int("writers", 8, "postgres: concurrent buyers, each placing and cancelling orders for its own seat")
	before      = flag.Duration("before", 10*time.Second, "postgres: traffic before the primary is deleted")
	after       = flag.Duration("after", 20*time.Second, "postgres: traffic after the database is ready again")
)

var run = strconv.FormatInt(time.Now().Unix(), 36)

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	var err error
	switch *scenario {
	case "payment":
		err = runPayment()
	case "postgres":
		err = runPostgres()
	default:
		err = fmt.Errorf("unknown scenario %q (payment or postgres)", *scenario)
	}
	if err != nil {
		log.Printf("FAIL: %v", err)
		os.Exit(1)
	}
	log.Print("PASS")
}

// ---- payment: delete the payment pods in the middle of checkouts ----

func runPayment() error {
	ev, err := setupEvent(2 * *orders)
	if err != nil {
		return err
	}
	log.Printf("==> wave 1: %d checkouts, then delete every payment-api and payment-worker pod (no grace)", *orders)
	if err := checkouts(ev.seats[:*orders], "w1", ev.id); err != nil {
		return err
	}
	killed := time.Now()
	for _, app := range []string{"payment-api", "payment-worker"} {
		if err := kubectl("-n", *appNS, "delete", "pod", "-l", "app.kubernetes.io/name="+app,
			"--grace-period=0", "--force", "--wait=false"); err != nil {
			return err
		}
	}
	if *down > 0 {
		log.Printf("    and keep payment at 0 replicas for %s", *down)
		if err := kubectl("-n", *appNS, "scale", "deployment/payment-api", "deployment/payment-worker", "--replicas=0"); err != nil {
			return err
		}
	}
	log.Printf("==> wave 2: %d checkouts while payment restarts", *orders)
	if err := checkouts(ev.seats[*orders:], "w2", ev.id); err != nil {
		return err
	}
	if *down > 0 {
		time.Sleep(time.Until(killed.Add(*down)))
		log.Print("==> payment scaled back up")
		if err := kubectl("-n", *appNS, "scale", "deployment/payment-api", "deployment/payment-worker", "--replicas=1"); err != nil {
			return err
		}
	}
	if err := kubectl("-n", *appNS, "rollout", "status", "deployment/payment-api", "deployment/payment-worker", "--timeout=5m"); err != nil {
		return err
	}
	log.Printf("    payment pods ready %s after the kill", since(killed))

	log.Printf("==> waiting up to %s for every saga of this run to finish", *settle)
	if err := waitSettled(ev.id, *settle); err != nil {
		return err
	}
	log.Printf("    settled %s after the kill", since(killed))
	return verify(ev.id, nil)
}

func checkouts(seats []string, wave, eventID string) error {
	var wg sync.WaitGroup
	errs := make(chan error, len(seats))
	for i, seat := range seats {
		wg.Go(func() {
			u, err := newUser(fmt.Sprintf("%s-%d", wave, i))
			if err != nil {
				errs <- err
				return
			}
			var order struct{ ID string }
			if err := call(http.MethodPost, "/v1/orders", u.token, "k8schaos-"+run+"-"+wave+strconv.Itoa(i),
				map[string]any{"event_id": eventID, "seat_ids": []string{seat}}, 201, &order); err != nil {
				errs <- err
				return
			}
			errs <- call(http.MethodPost, "/v1/orders/"+order.ID+"/confirm", u.token, "", nil, 202, nil)
		})
	}
	wg.Wait()
	close(errs)
	var all []error
	for err := range errs {
		all = append(all, err)
	}
	return errors.Join(all...)
}

func waitSettled(eventID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		rows, err := psql("booking", `SELECT status, count(*) FROM orders WHERE event_id = '`+eventID+`' GROUP BY 1 ORDER BY 1`)
		if err != nil {
			log.Printf("    (database not reachable: %v)", err)
		}
		state := strings.Join(rowsJoin(rows), ", ")
		if state != last {
			log.Printf("    orders: %s", state)
			last = state
		}
		if err == nil && !strings.Contains(state, "pending") && !strings.Contains(state, "confirming") {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not settled after %s: %s", timeout, state)
		}
		time.Sleep(2 * time.Second)
	}
}

// ---- postgres: delete the primary while users write ----

type sample struct {
	at   time.Time
	op   string
	fail string // "" = success
}

type recorder struct {
	mu      sync.Mutex
	samples []sample
}

func (r *recorder) add(op string, err error) {
	s := sample{at: time.Now(), op: op}
	if err != nil {
		s.fail = shortErr(err)
	}
	r.mu.Lock()
	r.samples = append(r.samples, s)
	r.mu.Unlock()
}

// ackedOrders: order id → the last status the API acknowledged ("pending" after 201, "cancelled" after 200).
type ackedOrders struct {
	mu sync.Mutex
	m  map[string]string
}

func (a *ackedOrders) set(id, status string) {
	a.mu.Lock()
	a.m[id] = status
	a.mu.Unlock()
}

func runPostgres() error {
	ev, err := setupEvent(*writers)
	if err != nil {
		return err
	}
	users := make([]*user, *writers)
	for i := range users {
		if users[i], err = newUser(fmt.Sprintf("pg-%d", i)); err != nil {
			return err
		}
	}
	restarts0, _ := podRestarts()

	var (
		rec      recorder
		acked    = &ackedOrders{m: map[string]string{}}
		stop     atomic.Bool
		wg       sync.WaitGroup
		attempts atomic.Int64
	)
	for i, u := range users {
		wg.Go(func() { writer(i, u, ev, &rec, acked, &stop, &attempts) })
	}
	wg.Go(func() { // a reader: the event's seat map, like browsing visitors
		for !stop.Load() {
			rec.add("read", call(http.MethodGet, "/v1/events/"+ev.id+"/seats", "", "", nil, 200, nil))
			time.Sleep(100 * time.Millisecond)
		}
	})

	time.Sleep(*before)
	primary, err := currentPrimary()
	if err != nil {
		return err
	}
	log.Printf("==> deleting the PostgreSQL primary %s (no grace)", primary)
	killed := time.Now()
	if err := kubectl("-n", *dataNS, "delete", "pod", primary, "--grace-period=0", "--force", "--wait=false"); err != nil {
		return err
	}
	time.Sleep(3 * time.Second) // let the operator notice before asking for Ready
	if err := kubectl("-n", *dataNS, "wait", "cluster/pg", "--for=condition=Ready", "--timeout=10m"); err != nil {
		return err
	}
	ready := since(killed)
	log.Printf("    cluster pg Ready again %s after the delete; traffic continues %s", ready, *after)
	time.Sleep(*after)
	stop.Store(true)
	wg.Wait()

	report(&rec, killed)
	restarts1, _ := podRestarts()
	for name, n := range restarts1 {
		if n > restarts0[name] {
			log.Printf("    pod %s restarted %d time(s)", name, n-restarts0[name])
		}
	}
	log.Printf("    %d write attempts", attempts.Load())

	return verify(ev.id, acked.m)
}

// writer loops: place an order for its own seat, then cancel it — each step retried with the same
// Idempotency-Key until the API answers, as a well-behaved client would.
func writer(i int, u *user, ev *event, rec *recorder, acked *ackedOrders, stop *atomic.Bool, attempts *atomic.Int64) {
	for n := 0; !stop.Load(); n++ {
		key := fmt.Sprintf("k8schaos-%s-pg%d-%d", run, i, n)
		var order struct{ ID, Status string }
		for !stop.Load() {
			attempts.Add(1)
			err := call(http.MethodPost, "/v1/orders", u.token, key,
				map[string]any{"event_id": ev.id, "seat_ids": []string{ev.seats[i]}}, 201, &order)
			rec.add("write", err)
			if err == nil {
				acked.set(order.ID, "pending")
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if order.ID == "" {
			return
		}
		for !stop.Load() {
			attempts.Add(1)
			err := call(http.MethodPost, "/v1/orders/"+order.ID+"/cancel", u.token, "", nil, 200, nil)
			var se *httpStatusError
			if errors.As(err, &se) && se.code == 409 { // a retry after a cancel that did commit
				err = nil
			}
			rec.add("write", err)
			if err == nil {
				acked.set(order.ID, "cancelled")
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		time.Sleep(time.Second) // per-user rate limit: 2 requests/s
	}
}

func report(rec *recorder, killed time.Time) {
	var firstFail, lastFail time.Time
	byErr := map[string]int{}
	total, failed := map[string]int{}, map[string]int{}
	for _, s := range rec.samples {
		total[s.op]++
		if s.fail == "" {
			continue
		}
		failed[s.op]++
		byErr[s.op+": "+s.fail]++
		if firstFail.IsZero() {
			firstFail = s.at
		}
		lastFail = s.at
	}
	log.Print("==> what the users saw")
	for _, op := range []string{"read", "write"} {
		log.Printf("    %-5s %5d requests, %4d failed", op, total[op], failed[op])
	}
	if firstFail.IsZero() {
		log.Print("    no failed request")
		return
	}
	log.Printf("    errors from +%s to +%s after the delete: %s of errors",
		firstFail.Sub(killed).Round(100*time.Millisecond), lastFail.Sub(killed).Round(100*time.Millisecond),
		lastFail.Sub(firstFail).Round(100*time.Millisecond))
	keys := make([]string, 0, len(byErr))
	for k := range byErr {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		log.Printf("    %4d × %s", byErr[k], k)
	}
	// Per second after the delete: successes / failures, to see the shape of the outage.
	buckets := map[int][2]int{}
	maxSec := 0
	for _, s := range rec.samples {
		sec := int(s.at.Sub(killed) / time.Second)
		if sec < -2 {
			continue
		}
		b := buckets[sec]
		if s.fail == "" {
			b[0]++
		} else {
			b[1]++
		}
		buckets[sec] = b
		maxSec = max(maxSec, sec)
	}
	var line strings.Builder
	for sec := -2; sec <= maxSec; sec++ {
		b := buckets[sec]
		mark := "."
		switch {
		case b[1] > 0 && b[0] == 0:
			mark = "X"
		case b[1] > 0:
			mark = "x"
		case b[0] == 0:
			mark = " "
		}
		line.WriteString(mark)
	}
	log.Printf("    per second from -2s (. ok, x some errors, X only errors): %s", line.String())
}

// ---- consistency checks (this run's event only) ----

func verify(eventID string, acked map[string]string) error {
	log.Print("==> checking the data")
	var problems []string
	if err := waitOutboxes(time.Minute); err != nil {
		problems = append(problems, err.Error())
	}

	rows, err := psql("booking", `SELECT id, status FROM orders WHERE event_id = '`+eventID+`'`)
	if err != nil {
		return err
	}
	status := map[string]string{}
	for _, r := range rows {
		status[r[0]] = r[1]
	}
	count := map[string]int{}
	for _, s := range status {
		count[s]++
	}
	log.Printf("    orders of this run: %v", count)

	lost, wrong := 0, 0
	for id, want := range acked {
		got, ok := status[id]
		switch {
		case !ok:
			lost++
			problems = append(problems, fmt.Sprintf("order %s was acknowledged (%s) but is not in the database", id, want))
		case want == "cancelled" && got != "cancelled":
			wrong++
			problems = append(problems, fmt.Sprintf("order %s: cancel acknowledged, status is %s", id, got))
		}
	}
	if acked != nil {
		log.Printf("    %d acknowledged orders: %d missing, %d with a lost cancel", len(acked), lost, wrong)
	}

	ids := make([]string, 0, len(status))
	for id := range status {
		ids = append(ids, "'"+id+"'")
	}
	payments := map[string]string{}
	if len(ids) > 0 {
		prow, err := psql("payment", `SELECT order_id, status FROM payments WHERE order_id IN (`+strings.Join(ids, ",")+`)`)
		if err != nil {
			return err
		}
		for _, r := range prow {
			payments[r[0]] = r[1]
		}
	}
	for id, s := range status {
		p := payments[id]
		switch s {
		case "confirmed":
			if p != "succeeded" {
				problems = append(problems, fmt.Sprintf("order %s confirmed but payment is %q", id, p))
			}
		case "failed":
			if p == "succeeded" || p == "pending" {
				problems = append(problems, fmt.Sprintf("order %s failed but payment is %q (charged without a ticket)", id, p))
			}
		case "pending", "confirming":
			if acked == nil {
				problems = append(problems, fmt.Sprintf("order %s still %s", id, s))
			}
		}
	}

	checks := []struct{ db, what, sql string }{
		{"booking", "sold seats without a confirmed order", `SELECT count(*) FROM seats s LEFT JOIN orders o ON o.id = s.order_id WHERE s.event_id = '` + eventID + `' AND s.status = 'sold' AND o.status IS DISTINCT FROM 'confirmed'`},
		{"booking", "seats of confirmed orders not sold", `SELECT count(*) FROM order_items i JOIN orders o ON o.id = i.order_id JOIN seats s ON s.id = i.seat_id WHERE o.event_id = '` + eventID + `' AND o.status = 'confirmed' AND (s.status <> 'sold' OR s.order_id <> o.id)`},
		{"booking", "seats held by finished orders", `SELECT count(*) FROM seats s JOIN orders o ON o.id = s.order_id WHERE s.event_id = '` + eventID + `' AND s.status = 'held' AND o.status NOT IN ('pending', 'confirming')`},
		{"payment", "unbalanced ledger transactions", `SELECT count(*) FROM (SELECT transaction_id FROM ledger_entries GROUP BY transaction_id HAVING sum(amount) <> 0) t`},
	}
	for _, c := range checks {
		r, err := psql(c.db, c.sql)
		if err != nil {
			return fmt.Errorf("%s: %w", c.what, err)
		}
		if len(r) != 1 || r[0][0] != "0" {
			problems = append(problems, fmt.Sprintf("%s: %v", c.what, r))
		}
	}
	if len(problems) > 0 {
		for _, p := range problems {
			log.Printf("    ✗ %s", p)
		}
		return fmt.Errorf("%d invariant violations", len(problems))
	}
	log.Print("    ✓ acknowledged writes present, confirmed ⇔ paid, failed ⇒ not charged, seats and ledger consistent")
	return nil
}

// waitOutboxes waits until both outboxes are empty: a relay that stopped publishing (stuck on a
// connection to a database pod that no longer exists) shows up here.
func waitOutboxes(timeout time.Duration) error {
	start := time.Now()
	for {
		var pending []string
		for _, db := range []string{"booking", "payment"} {
			r, err := psql(db, `SELECT count(*), coalesce(extract(epoch FROM now() - min(created_at))::int, 0) FROM outbox_messages WHERE published_at IS NULL`)
			if err == nil && len(r) == 1 && r[0][0] != "0" {
				pending = append(pending, fmt.Sprintf("%s outbox: %s unpublished, oldest %ss", db, r[0][0], r[0][1]))
			}
		}
		if len(pending) == 0 {
			log.Printf("    outboxes empty (waited %s)", since(start))
			return nil
		}
		if time.Since(start) > timeout {
			return fmt.Errorf("relay stuck? after %s: %s", timeout, strings.Join(pending, "; "))
		}
		time.Sleep(2 * time.Second)
	}
}

// ---- setup through the API ----

type user struct{ email, token string }

type event struct {
	id    string
	seats []string
}

func newUser(name string) (*user, error) {
	u := &user{email: fmt.Sprintf("k8schaos-%s-%s@example.com", run, name)}
	creds := map[string]string{"email": u.email, "password": "k8schaos-passw0rd!"}
	if err := call(http.MethodPost, "/v1/auth/register", "", "", creds, 201, nil); err != nil {
		return nil, err
	}
	return u, u.login()
}

func (u *user) login() error {
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	err := call(http.MethodPost, "/v1/auth/login", "", "", map[string]string{"email": u.email, "password": "k8schaos-passw0rd!"}, 200, &tok)
	u.token = tok.AccessToken
	return err
}

func setupEvent(seats int) (*event, error) {
	log.Printf("==> run %s against %s (context %s): creating an event with %d seats", run, *apiURL, *kubeContext, seats)
	admin, err := newUser("admin")
	if err != nil {
		return nil, fmt.Errorf("register (is the API reachable at %s?): %w", *apiURL, err)
	}
	if _, err := psql("booking", `UPDATE users SET role = 'admin' WHERE email = '`+admin.email+`'`); err != nil {
		return nil, err
	}
	if err := admin.login(); err != nil { // the role is in the token
		return nil, err
	}
	var venue, ev struct{ ID string }
	if err := call(http.MethodPost, "/v1/venues", admin.token, "", map[string]string{"name": "k8schaos " + run, "address": "chaos"}, 201, &venue); err != nil {
		return nil, err
	}
	start := time.Now().Add(30 * 24 * time.Hour).UTC()
	if err := call(http.MethodPost, "/v1/events", admin.token, "", map[string]any{
		"venue_id": venue.ID, "currency": "VND", "name": "k8schaos " + run,
		"starts_at": start.Format(time.RFC3339), "ends_at": start.Add(3 * time.Hour).Format(time.RFC3339),
	}, 201, &ev); err != nil {
		return nil, err
	}
	if err := call(http.MethodPost, "/v1/events/"+ev.ID+"/seats", admin.token, "", map[string]any{
		"rows": []map[string]any{{"section": "A", "row": "1", "from": 1, "to": seats, "price": 100000}},
	}, 201, nil); err != nil {
		return nil, err
	}
	if err := call(http.MethodPost, "/v1/events/"+ev.ID+"/publish", admin.token, "", nil, 200, nil); err != nil {
		return nil, err
	}
	var seatMap struct {
		Items []struct{ ID string } `json:"items"`
	}
	if err := call(http.MethodGet, "/v1/events/"+ev.ID+"/seats", "", "", nil, 200, &seatMap); err != nil {
		return nil, err
	}
	out := &event{id: ev.ID}
	for _, s := range seatMap.Items {
		out.seats = append(out.seats, s.ID)
	}
	return out, nil
}

// ---- helpers ----

type httpStatusError struct {
	code int
	body string
}

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.code, e.body) }

var client = &http.Client{Timeout: 10 * time.Second}

func call(method, path, token, idemKey string, in any, want int, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, *apiURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want && (resp.StatusCode/100 != 2 || want/100 != 2) {
		return &httpStatusError{code: resp.StatusCode, body: strings.TrimSpace(string(b))}
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func shortErr(err error) string {
	var se *httpStatusError
	if errors.As(err, &se) {
		return "HTTP " + strconv.Itoa(se.code)
	}
	s := err.Error()
	for _, k := range []string{"connection refused", "connection reset", "EOF", "timeout", "Client.Timeout"} {
		if strings.Contains(s, k) {
			return k
		}
	}
	return s
}

func kubectl(args ...string) error {
	cmd := exec.Command(*kubectlBin, append([]string{"--context", *kubeContext}, args...)...) //nolint:gosec,noctx // our own tool
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("kubectl %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}

func currentPrimary() (string, error) {
	out, err := exec.Command(*kubectlBin, "--context", *kubeContext, "-n", *dataNS, "get", "cluster", "pg", //nolint:gosec,noctx // our own tool
		"-o", "jsonpath={.status.currentPrimary}").Output()
	if err != nil || len(out) == 0 {
		return "", fmt.Errorf("current primary of cluster pg: %w", err)
	}
	return string(out), nil
}

// psql runs one statement as the postgres superuser inside the primary pod and returns the rows.
func psql(db, sql string) ([][]string, error) {
	primary, err := currentPrimary()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(*kubectlBin, "--context", *kubeContext, "-n", *dataNS, "exec", "-i", primary, "-c", "postgres", "--", //nolint:gosec,noctx // our own tool
		"psql", "-X", "-q", "-A", "-t", "-F", "\t", "-v", "ON_ERROR_STOP=1", "-d", db, "-c", sql)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("psql %s: %w: %s", db, err, strings.TrimSpace(stderr.String()))
	}
	var rows [][]string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			rows = append(rows, strings.Split(line, "\t"))
		}
	}
	return rows, nil
}

func podRestarts() (map[string]int, error) {
	out, err := exec.Command(*kubectlBin, "--context", *kubeContext, "-n", *appNS, "get", "pods", "-o", //nolint:gosec,noctx // our own tool
		`jsonpath={range .items[*]}{.metadata.name}{" "}{.status.containerStatuses[0].restartCount}{"\n"}{end}`).Output()
	if err != nil {
		return nil, err
	}
	m := map[string]int{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if name, n, ok := strings.Cut(line, " "); ok {
			m[name], _ = strconv.Atoi(n)
		}
	}
	return m, nil
}

func rowsJoin(rows [][]string) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, strings.Join(r, " "))
	}
	return out
}

func since(t time.Time) time.Duration { return time.Since(t).Round(100 * time.Millisecond) }
