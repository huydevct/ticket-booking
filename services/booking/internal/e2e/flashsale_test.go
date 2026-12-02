package e2e_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/huydevct/ticket-booking/services/booking/internal/config"
)

type queueBody struct {
	Status               string  `json:"status"`
	Position             int     `json:"position"`
	QueueSize            int     `json:"queue_size"`
	EstimatedWaitSeconds int     `json:"estimated_wait_seconds"`
	AdmissionToken       *string `json:"admission_token"`
}

// flashSale creates a published event with a waiting room and n seats.
func (e *env) flashSale(admin string, n int) (string, []string) {
	e.t.Helper()
	start := t0.Add(7 * 24 * time.Hour)
	r := e.do(http.MethodPost, "/v1/events", map[string]any{
		"venue_id": e.createVenue(admin), "currency": "VND", "name": "Flash Sale Night",
		"starts_at": start, "ends_at": start.Add(3 * time.Hour), "waiting_room": true,
	}, bearer(admin))
	expectStatus(e.t, r, http.StatusCreated)
	var ev struct {
		ID          string `json:"id"`
		WaitingRoom bool   `json:"waiting_room"`
	}
	r.json(e.t, &ev)
	if !ev.WaitingRoom {
		e.t.Fatal("event was created without its waiting room")
	}
	expectStatus(e.t, e.do(http.MethodPost, "/v1/events/"+ev.ID+"/seats", seatRows(1, n), bearer(admin)), http.StatusCreated)
	expectStatus(e.t, e.do(http.MethodPost, "/v1/events/"+ev.ID+"/publish", nil, bearer(admin)), http.StatusOK)
	return ev.ID, e.seatIDs(ev.ID)
}

func (e *env) queue(method, eventID, token string) (response, queueBody) {
	e.t.Helper()
	r := e.do(method, "/v1/events/"+eventID+"/queue", nil, bearer(token))
	var q queueBody
	if r.status == http.StatusOK {
		r.json(e.t, &q)
	}
	return r, q
}

func (e *env) buy(token, admission, eventID, key string, seats ...string) response {
	e.t.Helper()
	opts := []opt{bearer(token), header("Idempotency-Key", key)}
	if admission != "" {
		opts = append(opts, header("Admission-Token", admission))
	}
	return e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats...), opts...)
}

func TestWaitingRoom(t *testing.T) {
	e := newEnv(t) // admits 2 users per second
	admin := e.admin()
	eventID, seats := e.flashSale(admin, 10)
	a, b, c := e.user("a@example.com"), e.user("b@example.com"), e.user("c@example.com")

	// Without an admission token the order is refused and the client is told where to go.
	r := e.buy(a, "", eventID, "a-1", seats[0])
	expectStatus(t, r, http.StatusForbidden)
	if detail, _ := r.problem(t)["detail"].(string); !strings.Contains(detail, "/queue") {
		t.Errorf("403 must point to the queue: %s", r.body)
	}
	if r, _ := e.queue(http.MethodGet, eventID, a); r.status != http.StatusNotFound {
		t.Errorf("status before joining = %d, want 404", r.status)
	}

	// The first two are admitted at once, the third waits.
	_, qa := e.queue(http.MethodPost, eventID, a)
	_, qb := e.queue(http.MethodPost, eventID, b)
	rc, qc := e.queue(http.MethodPost, eventID, c)
	if qa.Status != "admitted" || qa.AdmissionToken == nil || qb.Status != "admitted" {
		t.Fatalf("first two must be admitted: %+v %+v", qa, qb)
	}
	if qc.Status != "waiting" || qc.Position != 1 || qc.QueueSize != 3 || qc.AdmissionToken != nil || rc.header.Get("Retry-After") != "1" {
		t.Fatalf("third must wait at position 1 with Retry-After 1: %+v %v", qc, rc.header)
	}
	if _, again := e.queue(http.MethodPost, eventID, c); again.Position != 1 || again.QueueSize != 3 {
		t.Errorf("joining again must keep the place: %+v", again)
	}

	expectStatus(t, e.buy(a, *qa.AdmissionToken, eventID, "a-1", seats[0]), http.StatusCreated)
	// A token is personal and bound to its event.
	expectStatus(t, e.buy(c, *qa.AdmissionToken, eventID, "c-1", seats[1]), http.StatusForbidden)
	other, otherSeats := e.flashSale(admin, 1)
	expectStatus(t, e.buy(a, *qa.AdmissionToken, other, "a-2", otherSeats[0]), http.StatusForbidden)

	// One second later the next batch is in.
	e.clock.Advance(time.Second)
	_, qc = e.queue(http.MethodGet, eventID, c)
	if qc.Status != "admitted" || qc.AdmissionToken == nil {
		t.Fatalf("third must be admitted after one interval: %+v", qc)
	}
	expectStatus(t, e.buy(c, *qc.AdmissionToken, eventID, "c-1", seats[1]), http.StatusCreated)

	// Tokens expire; the queue hands out a fresh one (the user stays admitted).
	e.clock.Advance(11 * time.Minute)
	expectStatus(t, e.buy(b, *qb.AdmissionToken, eventID, "b-1", seats[2]), http.StatusForbidden)
	_, qb = e.queue(http.MethodGet, eventID, b)
	expectStatus(t, e.buy(b, *qb.AdmissionToken, eventID, "b-1", seats[2]), http.StatusCreated)

	// Events without a waiting room have no queue.
	plain, _ := e.publishedEvent(admin, 1)
	if r, _ := e.queue(http.MethodPost, plain, a); r.status != http.StatusConflict {
		t.Errorf("queue of a normal event = %d, want 409", r.status)
	}
}

func TestRateLimitPerUser(t *testing.T) {
	e := newEnvWith(t, func(c *config.Config) { c.RateLimit = config.RateLimit{PerSecond: 1, Burst: 2} })
	admin := e.admin()
	eventID, seats := e.publishedEvent(admin, 5)
	a, b := e.user("a@example.com"), e.user("b@example.com")

	r := e.buy(a, "", eventID, "a-1", seats[0])
	expectStatus(t, r, http.StatusCreated)
	if r.header.Get("RateLimit-Limit") != "2" || r.header.Get("RateLimit-Remaining") != "1" {
		t.Errorf("rate limit headers: %v", r.header)
	}
	expectStatus(t, e.buy(a, "", eventID, "a-2", seats[1]), http.StatusCreated)
	r = e.buy(a, "", eventID, "a-3", seats[2])
	expectStatus(t, r, http.StatusTooManyRequests)
	if r.header.Get("Retry-After") != "1" {
		t.Errorf("Retry-After = %q, want 1", r.header.Get("Retry-After"))
	}

	// Reads are not limited, and other users have their own bucket.
	expectStatus(t, e.do(http.MethodGet, "/v1/events/"+eventID+"/seats", nil, bearer(a)), http.StatusOK)
	expectStatus(t, e.buy(b, "", eventID, "b-1", seats[3]), http.StatusCreated)

	e.clock.Advance(time.Second)
	expectStatus(t, e.buy(a, "", eventID, "a-3", seats[2]), http.StatusCreated)
}
