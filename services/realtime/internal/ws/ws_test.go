package ws_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"go.uber.org/goleak"

	"github.com/huydevct/ticket-booking/services/realtime/internal/hub"
	"github.com/huydevct/ticket-booking/services/realtime/internal/ws"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

type fixture struct {
	hub     *hub.Hub
	handler *ws.Handler
	srv     *httptest.Server
	metrics *recorder
}

func newFixture(t *testing.T, buf int, cfg ws.Config) *fixture {
	t.Helper()
	if cfg.PingInterval == 0 {
		cfg.PingInterval = time.Minute
	}
	if cfg.PingTimeout == 0 {
		cfg.PingTimeout = time.Second
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = time.Second
	}
	if cfg.MaxConnections == 0 {
		cfg.MaxConnections = 100
	}
	f := &fixture{hub: hub.New(buf, nil), metrics: &recorder{}}
	f.handler = ws.New(cfg, f.hub, slog.New(slog.DiscardHandler), f.metrics)
	mux := http.NewServeMux()
	mux.Handle("GET /v1/events/{id}/seats/live", f.handler)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := f.handler.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		f.srv.Close()
	})
	return f
}

func (f *fixture) url(eventID string) string {
	return "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/v1/events/" + eventID + "/seats/live"
}

// dial connects and waits for the "subscribed" message: from then on, published updates arrive.
func (f *fixture) dial(t *testing.T, eventID string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, f.url(eventID), nil) //nolint:bodyclose // coder/websocket: never needs closing
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	var hello map[string]string
	if err := readJSON(ctx, c, &hello); err != nil || hello["type"] != "subscribed" || hello["event_id"] != eventID {
		t.Fatalf("hello = %v, %v", hello, err)
	}
	return c
}

func readJSON(ctx context.Context, c *websocket.Conn, dst any) error {
	_, data, err := c.Read(ctx)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStreamsUpdatesOfTheEventInOrder(t *testing.T) {
	f := newFixture(t, 16, ws.Config{})
	event, other := uuid.NewString(), uuid.NewString()
	c := f.dial(t, event)

	f.hub.Publish(other, []byte(`{"n":-1}`))
	for i := range 5 {
		f.hub.Publish(event, []byte(`{"n":`+string(rune('0'+i))+`}`))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for i := range 5 {
		var m struct{ N int }
		if err := readJSON(ctx, c, &m); err != nil || m.N != i {
			t.Fatalf("message %d = %+v, %v", i, m, err)
		}
	}
}

// TestStuckClientIsCutOff: a client that stops reading cannot make the server buffer without
// limit — it is disconnected, and everything it held is released.
func TestStuckClientIsCutOff(t *testing.T) {
	f := newFixture(t, 4, ws.Config{WriteTimeout: 200 * time.Millisecond})
	event := uuid.NewString()
	f.dial(t, event) // and never read again

	big := []byte(`"` + strings.Repeat("x", 32<<10) + `"`)
	for range 2000 { // ~64 MB: far more than socket buffers hold
		if f.hub.Publish(event, big) == 0 && f.hub.Subscribers(event) == 0 {
			break
		}
	}
	waitFor(t, "the stuck client to be disconnected", func() bool { return f.handler.Connections() == 0 })
	if f.hub.Subscribers(event) != 0 {
		t.Error("the subscriber must be gone")
	}
	if r := f.metrics.reason(); r != ws.ReasonWrite && r != ws.ReasonSlow {
		t.Errorf("close reason = %q, want write_failed or slow_consumer", r)
	}
}

// TestSlowClientIsDropped: when its buffer overflows the client is disconnected at once (it must
// reconnect and reload the seat map), while the hub keeps serving the others.
func TestSlowClientIsDropped(t *testing.T) {
	f := newFixture(t, 1, ws.Config{})
	event := uuid.NewString()
	c := f.dial(t, event)
	// Publishing from here is much faster than writing to a socket: the single slot overflows.
	for range 1000 {
		f.hub.Publish(event, []byte(`{}`))
		if f.hub.Subscribers(event) == 0 {
			break
		}
	}
	if f.hub.Subscribers(event) != 0 {
		t.Skip("the writer kept up with 1000 messages; cannot provoke an overflow on this machine")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("the slow client was not disconnected")
			}
			break
		}
	}
	waitFor(t, "the server side to finish", func() bool { return f.handler.Connections() == 0 })
	if r := f.metrics.reason(); r != ws.ReasonSlow {
		t.Errorf("close reason = %q, want %q", r, ws.ReasonSlow)
	}
}

func TestDeadPeerIsDetectedByPing(t *testing.T) {
	f := newFixture(t, 4, ws.Config{PingInterval: 50 * time.Millisecond, PingTimeout: 30 * time.Millisecond})
	f.dial(t, uuid.NewString()) // never reads, so never answers pings
	waitFor(t, "the silent client to be disconnected", func() bool { return f.handler.Connections() == 0 })
	if r := f.metrics.reason(); r != ws.ReasonPing {
		t.Errorf("close reason = %q, want %q", r, ws.ReasonPing)
	}
}

func TestLiveClientAnswersPings(t *testing.T) {
	f := newFixture(t, 4, ws.Config{PingInterval: 20 * time.Millisecond, PingTimeout: 500 * time.Millisecond})
	c := f.dial(t, uuid.NewString())
	ctx := c.CloseRead(t.Context()) // reads control frames: pongs are sent
	time.Sleep(200 * time.Millisecond)
	if f.handler.Connections() != 1 || ctx.Err() != nil {
		t.Fatalf("a responsive client must stay connected (connections %d)", f.handler.Connections())
	}
}

func TestClientDataMessageClosesTheConnection(t *testing.T) {
	f := newFixture(t, 4, ws.Config{})
	c := f.dial(t, uuid.NewString())
	if err := c.Write(t.Context(), websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	// Reading completes the close handshake the server started.
	if _, _, err := c.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("want close 1008 policy violation, got %v", err)
	}
	waitFor(t, "the connection to close", func() bool { return f.handler.Connections() == 0 })
}

func TestRejections(t *testing.T) {
	f := newFixture(t, 4, ws.Config{MaxConnections: 1})
	event := uuid.NewString()

	res, err := http.Get(f.srv.URL + "/v1/events/not-a-uuid/seats/live")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("bad id: %d", res.StatusCode)
	}

	f.dial(t, event)
	_, res, err = websocket.Dial(t.Context(), f.url(event), nil)
	if err == nil || res == nil || res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("over the connection limit: want 503, got %v %v", res, err)
	}
	if res != nil {
		_ = res.Body.Close()
	}

	origin := http.Header{"Origin": {"https://evil.example"}}
	_, res, err = websocket.Dial(t.Context(), f.url(uuid.NewString()), &websocket.DialOptions{HTTPHeader: origin})
	if err == nil {
		t.Error("a foreign browser origin must be refused")
	}
	if res != nil {
		_ = res.Body.Close()
	}
}

func TestShutdownTellsClientsToReconnect(t *testing.T) {
	f := newFixture(t, 4, ws.Config{})
	clients := []*websocket.Conn{f.dial(t, uuid.NewString()), f.dial(t, uuid.NewString())}

	var wg sync.WaitGroup
	codes := make([]websocket.StatusCode, len(clients))
	for i, c := range clients {
		wg.Go(func() {
			_, _, err := c.Read(context.Background())
			codes[i] = websocket.CloseStatus(err)
		})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := f.handler.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	for i, code := range codes {
		if code != websocket.StatusGoingAway {
			t.Errorf("client %d close status = %v, want 1001 going away", i, code)
		}
	}
	_, res, err := websocket.Dial(t.Context(), f.url(uuid.NewString()), nil)
	if err == nil || res == nil || res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("after shutdown: want 503, got %v", err)
	}
	if res != nil {
		_ = res.Body.Close()
	}
}

type recorder struct {
	mu      sync.Mutex
	reasons []string
}

func (r *recorder) Opened()         {}
func (r *recorder) Rejected(string) {}
func (r *recorder) Closed(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reasons = append(r.reasons, reason)
}

func (r *recorder) reason() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reasons) == 0 {
		return ""
	}
	return r.reasons[len(r.reasons)-1]
}
