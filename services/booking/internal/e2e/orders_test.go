package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huydevct/ticket-booking/services/booking/internal/app"
)

// publishedEvent creates a published event with n seats (A/1/1..n) and returns its ID and seat IDs.
func (e *env) publishedEvent(admin string, n int) (string, []string) {
	e.t.Helper()
	eventID := e.createEvent(admin, e.createVenue(admin), 7*24*time.Hour)
	expectStatus(e.t, e.do(http.MethodPost, "/v1/events/"+eventID+"/seats", seatRows(1, n), bearer(admin)), http.StatusCreated)
	expectStatus(e.t, e.do(http.MethodPost, "/v1/events/"+eventID+"/publish", nil, bearer(admin)), http.StatusOK)
	return eventID, e.seatIDs(eventID)
}

func (e *env) seatIDs(eventID string) []string {
	e.t.Helper()
	var m struct{ Items []struct{ ID string } }
	e.do(http.MethodGet, "/v1/events/"+eventID+"/seats", nil).json(e.t, &m)
	out := make([]string, len(m.Items))
	for i, it := range m.Items {
		out[i] = it.ID
	}
	return out
}

func (e *env) seatStatus(eventID string) map[string]string {
	e.t.Helper()
	var m struct{ Items []struct{ ID, Status string } }
	e.do(http.MethodGet, "/v1/events/"+eventID+"/seats", nil).json(e.t, &m)
	out := map[string]string{}
	for _, it := range m.Items {
		out[it.ID] = it.Status
	}
	return out
}

// user registers and logs in a buyer, returning an access token.
func (e *env) user(email string) string {
	e.t.Helper()
	e.register(email)
	return e.login(email).AccessToken
}

type orderBody struct {
	ID            string    `json:"id"`
	Status        string    `json:"status"`
	FailureReason string    `json:"failure_reason"`
	ExpiresAt     time.Time `json:"expires_at"`
	TotalAmount   int64     `json:"total_amount"`
	Items         []struct {
		SeatID string `json:"seat_id"`
	} `json:"items"`
}

func placeBody(eventID string, seats ...string) map[string]any {
	return map[string]any{"event_id": eventID, "seat_ids": seats}
}

func TestOrderFlow(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	eventID, seats := e.publishedEvent(admin, 5)
	alice, bob := e.user("alice@example.com"), e.user("bob@example.com")

	t.Run("idempotency key is required", func(t *testing.T) {
		r := e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[0]), bearer(alice))
		expectStatus(t, r, http.StatusBadRequest)
	})
	expectStatus(t, e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[0]), header("Idempotency-Key", "k0")), http.StatusUnauthorized)

	r := e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[1], seats[0]), bearer(alice), header("Idempotency-Key", "alice-1"))
	expectStatus(t, r, http.StatusCreated)
	var order orderBody
	r.json(t, &order)
	if order.Status != "pending" || order.TotalAmount != 1_000_000 || len(order.Items) != 2 {
		t.Fatalf("order = %+v", order)
	}
	var raw map[string]any
	r.json(t, &raw)
	for _, f := range []string{"created_at", "updated_at", "expires_at"} {
		if s, _ := raw[f].(string); !strings.HasSuffix(s, "Z") {
			t.Errorf("%s = %q, timestamps must be returned in UTC", f, s)
		}
	}
	if st := e.seatStatus(eventID); st[seats[0]] != "held" || st[seats[1]] != "held" || st[seats[2]] != "available" {
		t.Errorf("seat map after hold = %v", st)
	}

	t.Run("replay returns the same order", func(t *testing.T) {
		// Same seats in another order: the request fingerprint sorts them.
		r := e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[0], seats[1]), bearer(alice), header("Idempotency-Key", "alice-1"))
		expectStatus(t, r, http.StatusCreated)
		var again orderBody
		r.json(t, &again)
		if again.ID != order.ID || r.header.Get("Idempotent-Replayed") != "true" {
			t.Errorf("replay = %+v, header %q", again, r.header.Get("Idempotent-Replayed"))
		}
	})

	t.Run("same key, different request", func(t *testing.T) {
		r := e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[2]), bearer(alice), header("Idempotency-Key", "alice-1"))
		expectStatus(t, r, http.StatusUnprocessableEntity)
	})

	t.Run("keys are per user", func(t *testing.T) {
		r := e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[1], seats[2]), bearer(bob), header("Idempotency-Key", "alice-1"))
		expectStatus(t, r, http.StatusConflict) // bob's own new request: seat 1 is taken
		if detail, _ := r.problem(t)["detail"].(string); !strings.Contains(detail, seats[1]) {
			t.Errorf("conflict must name the unavailable seat: %v", r.problem(t)["detail"])
		}
		if st := e.seatStatus(eventID); st[seats[2]] != "available" {
			t.Error("a failed order must not keep any of its seats (all or nothing)")
		}
	})

	t.Run("orders are private", func(t *testing.T) {
		expectStatus(t, e.do(http.MethodGet, "/v1/orders/"+order.ID, nil, bearer(bob)), http.StatusNotFound)
		expectStatus(t, e.do(http.MethodPost, "/v1/orders/"+order.ID+"/confirm", nil, bearer(bob)), http.StatusNotFound)
		expectStatus(t, e.do(http.MethodGet, "/v1/orders/"+order.ID, nil, bearer(alice)), http.StatusOK)
		expectStatus(t, e.do(http.MethodGet, "/v1/orders/"+order.ID, nil, bearer(admin)), http.StatusOK)
	})

	t.Run("bad input", func(t *testing.T) {
		expectStatus(t, e.do(http.MethodPost, "/v1/orders", placeBody(eventID), bearer(bob), header("Idempotency-Key", "b1")), http.StatusBadRequest)
		expectStatus(t, e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[3], seats[3]), bearer(bob), header("Idempotency-Key", "b2")), http.StatusBadRequest)
		expectStatus(t, e.do(http.MethodPost, "/v1/orders", placeBody("0193e1c4-0000-7000-8000-000000000000", seats[3]), bearer(bob), header("Idempotency-Key", "b3")), http.StatusBadRequest)
		expectStatus(t, e.do(http.MethodPost, "/v1/orders", placeBody(eventID, "0193e1c4-0000-7000-8000-000000000000"), bearer(bob), header("Idempotency-Key", "b4")), http.StatusConflict)
	})

	// Confirm starts the payment saga; the payment's success sells the seats.
	r = e.do(http.MethodPost, "/v1/orders/"+order.ID+"/confirm", nil, bearer(alice))
	expectStatus(t, r, http.StatusAccepted)
	e.pay(order.ID, app.OutcomeSucceeded, "")
	if st := e.seatStatus(eventID); st[seats[0]] != "sold" || st[seats[1]] != "sold" {
		t.Errorf("seat map after confirm = %v", st)
	}
	expectStatus(t, e.do(http.MethodPost, "/v1/orders/"+order.ID+"/cancel", nil, bearer(alice)), http.StatusConflict)
	expectStatus(t, e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[0]), bearer(bob), header("Idempotency-Key", "b5")), http.StatusConflict)

	// Cancel releases seats immediately.
	r = e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[4]), bearer(bob), header("Idempotency-Key", "b6"))
	expectStatus(t, r, http.StatusCreated)
	var bobs orderBody
	r.json(t, &bobs)
	expectStatus(t, e.do(http.MethodPost, "/v1/orders/"+bobs.ID+"/cancel", nil, bearer(bob)), http.StatusOK)
	if st := e.seatStatus(eventID); st[seats[4]] != "available" {
		t.Errorf("seat after cancel = %s", st[seats[4]])
	}
	expectStatus(t, e.do(http.MethodPost, "/v1/orders/"+bobs.ID+"/confirm", nil, bearer(bob)), http.StatusConflict)
}

func TestOrderExpiry(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	eventID, seats := e.publishedEvent(admin, 2)
	alice := e.user("alice@example.com")
	e.user("bob@example.com")

	var first orderBody
	r := e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[0], seats[1]), bearer(alice), header("Idempotency-Key", "a1"))
	expectStatus(t, r, http.StatusCreated)
	r.json(t, &first)

	e.clock.Advance(10*time.Minute + time.Second)

	// Lazy reclaim: the seat looks available and can be held before the worker runs.
	if st := e.seatStatus(eventID); st[seats[0]] != "available" {
		t.Fatalf("expired hold must look available, got %s", st[seats[0]])
	}
	// (Access tokens live 15 minutes, so the tokens from before the jump are still valid.)
	bob := e.login("bob@example.com").AccessToken
	expectStatus(t, e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[0]), bearer(bob), header("Idempotency-Key", "b1")), http.StatusCreated)

	// The first order can no longer be paid for.
	expectStatus(t, e.do(http.MethodPost, "/v1/orders/"+first.ID+"/confirm", nil, bearer(alice)), http.StatusConflict)

	// The worker expires the old order and frees only the seat still pointing at it.
	n, err := e.srv.Expirer.ExpireDue(t.Context(), 10)
	if err != nil || n != 1 {
		t.Fatalf("ExpireDue = %d, %v", n, err)
	}
	var got orderBody
	e.do(http.MethodGet, "/v1/orders/"+first.ID, nil, bearer(alice)).json(t, &got)
	if got.Status != "expired" {
		t.Errorf("first order status = %s", got.Status)
	}
	var owner, status string
	if err := testDB.Pool.QueryRow(t.Context(), `SELECT s.status, u.email FROM seats s JOIN orders o ON o.id = s.order_id JOIN users u ON u.id = o.user_id WHERE s.id = $1`, seats[0]).Scan(&status, &owner); err != nil {
		t.Fatal(err)
	}
	if status != "held" || owner != "bob@example.com" {
		t.Errorf("reclaimed seat must stay held by bob, got %s by %s", status, owner)
	}
	if st := e.seatStatus(eventID); st[seats[1]] != "available" {
		t.Errorf("seat 1 must be released, got %s", st[seats[1]])
	}
	if n, _ := e.srv.Expirer.ExpireDue(t.Context(), 10); n != 0 {
		t.Errorf("second run expired %d orders, want 0", n)
	}
}

// TestSeatContention fires many concurrent orders at a few seats, for every hold strategy,
// and checks that no seat ends up in two orders.
func TestSeatContention(t *testing.T) {
	for _, strategy := range []string{app.StrategyConditional, app.StrategyPessimistic, app.StrategyRedis} {
		t.Run(strategy, func(t *testing.T) {
			e := newEnvWithStrategy(t, strategy)
			admin := e.admin()
			eventID, seats := e.publishedEvent(admin, 6)

			const buyers = 40
			tokens := make([]string, buyers)
			for i := range tokens {
				tokens[i] = e.user(fmt.Sprintf("buyer%d@example.com", i))
			}

			type result struct {
				status int
				order  orderBody
			}
			results := make([]result, buyers)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range buyers {
				// 1 or 2 random seats out of 6: overlapping multi-seat orders also exercise lock ordering.
				pick := rand.Perm(len(seats))[:1+i%2]
				body := map[string]any{"event_id": eventID, "seat_ids": []string{seats[pick[0]]}}
				if len(pick) == 2 {
					body["seat_ids"] = []string{seats[pick[0]], seats[pick[1]]}
				}
				wg.Go(func() {
					<-start
					status, raw := e.rawPost("/v1/orders", body, tokens[i], fmt.Sprintf("key-%d", i))
					results[i].status = status
					_ = json.Unmarshal(raw, &results[i].order)
				})
			}
			close(start)
			wg.Wait()

			won := map[string]string{} // seat -> order
			for i, r := range results {
				switch r.status {
				case http.StatusCreated:
					for _, it := range r.order.Items {
						if prev, dup := won[it.SeatID]; dup {
							t.Fatalf("seat %s sold twice: orders %s and %s", it.SeatID, prev, r.order.ID)
						}
						won[it.SeatID] = r.order.ID
					}
				case http.StatusConflict:
				default:
					t.Errorf("buyer %d: unexpected status %d", i, r.status)
				}
			}
			if len(won) == 0 {
				t.Fatal("nobody won a seat")
			}

			// The database must agree with the API responses.
			rows, err := testDB.Pool.Query(t.Context(), `SELECT id::text, order_id::text FROM seats WHERE event_id = $1 AND status = 'held'`, eventID)
			if err != nil {
				t.Fatal(err)
			}
			held := map[string]string{}
			for rows.Next() {
				var seat, order string
				if err := rows.Scan(&seat, &order); err != nil {
					t.Fatal(err)
				}
				held[seat] = order
			}
			rows.Close()
			if fmt.Sprint(sortedMap(held)) != fmt.Sprint(sortedMap(won)) {
				t.Errorf("database holds %v\nAPI reported %v", held, won)
			}
			t.Logf("%s: %d seats won by %d buyers", strategy, len(won), buyers)
		})
	}
}

func sortedMap(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// rawPost is a goroutine-safe request helper (no t.Fatal, no contract validation).
func (e *env) rawPost(path string, body any, token, idemKey string) (int, []byte) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, e.url+path, bytes.NewReader(b))
	if err != nil {
		return 0, nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", idemKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw
}

// TestExpiryWorkersDoNotOverlap runs several expirers at once: SKIP LOCKED must give each order to exactly one.
func TestExpiryWorkersDoNotOverlap(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	eventID, seats := e.publishedEvent(admin, 30)
	buyer := e.user("buyer@example.com")
	for i, s := range seats {
		expectStatus(t, e.do(http.MethodPost, "/v1/orders", placeBody(eventID, s), bearer(buyer), header("Idempotency-Key", fmt.Sprint(i))), http.StatusCreated)
	}
	e.clock.Advance(11 * time.Minute)

	var mu sync.Mutex
	total := 0
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				n, err := e.srv.Expirer.ExpireDue(t.Context(), 3)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				total += n
				mu.Unlock()
				if n == 0 {
					return
				}
			}
		})
	}
	wg.Wait()
	if total != len(seats) {
		t.Errorf("expired %d orders in total, want %d (no order processed twice or skipped)", total, len(seats))
	}
	var pending int
	_ = testDB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM orders WHERE status = 'pending'`).Scan(&pending)
	if pending != 0 {
		t.Errorf("%d orders still pending", pending)
	}
}
