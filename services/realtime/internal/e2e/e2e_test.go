// Package e2e_test runs two replicas of the realtime service against a real Redpanda and checks
// that a client connected to either replica receives the seat updates of its event.
package e2e_test

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protojson"

	bookingv1 "github.com/huydevct/ticket-booking/gen/go/booking/v1"
	"github.com/huydevct/ticket-booking/pkg/admin"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/testkit/redpandatest"
	"github.com/huydevct/ticket-booking/services/realtime/internal/config"
	"github.com/huydevct/ticket-booking/services/realtime/internal/feed"
	"github.com/huydevct/ticket-booking/services/realtime/internal/server"
)

var cluster *redpandatest.Cluster

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping realtime e2e tests (need Docker)")
		os.Exit(0)
	}
	var err error
	if cluster, err = redpandatest.Start(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	cluster.Close()
	os.Exit(code)
}

type replica struct {
	srv  *server.Server
	http *httptest.Server
}

// startReplica runs one instance of the service — the same wiring as cmd/api.
func startReplica(t *testing.T, topic string) *replica {
	t.Helper()
	cfg := config.Config{
		Kafka: config.Kafka{Brokers: cluster.Brokers, Topic: topic},
		WS: config.WS{
			ClientBuffer: 64, PingInterval: 20 * time.Second, PingTimeout: 5 * time.Second,
			WriteTimeout: 5 * time.Second, MaxConnections: 100,
		},
	}
	reader, err := kafkax.NewTailReader(cluster.Config(redpandatest.Unique("realtime")), topic)
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg, reader, admin.NewRegistry(), slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	var feedDone sync.WaitGroup
	feedDone.Go(func() { srv.Feed.Run(ctx) })
	r := &replica{srv: srv, http: httptest.NewServer(srv.Handler)}
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = srv.WS.Shutdown(sctx)
		r.http.Close()
		cancel()
		feedDone.Wait()
		reader.Close()
	})
	return r
}

type client struct {
	conn    *websocket.Conn
	updates chan feed.Update
}

// connect opens a live seat map on a replica and collects its updates.
func (r *replica) connect(t *testing.T, eventID string) *client {
	t.Helper()
	url := "ws" + strings.TrimPrefix(r.http.URL, "http") + "/v1/events/" + eventID + "/seats/live"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	if _, hello, err := conn.Read(ctx); err != nil || !strings.Contains(string(hello), `"subscribed"`) {
		t.Fatalf("hello: %s %v", hello, err)
	}
	c := &client{conn: conn, updates: make(chan feed.Update, 100)}
	go func() {
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var u feed.Update
			if json.Unmarshal(data, &u) == nil {
				c.updates <- u
			}
		}
	}()
	return c
}

func produce(t *testing.T, cl *kgo.Client, topic string, m *bookingv1.SeatsChanged) {
	t.Helper()
	payload, err := protojson.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	msg := kafkax.Message{
		ID: uuid.NewString(), Type: feed.TypeSeatsChanged, Source: "booking", Time: time.Now(),
		Topic: topic, Key: m.GetEventId(), ContentType: kafkax.ContentTypeJSON, Payload: payload,
	}
	if err := cl.ProduceSync(t.Context(), msg.Record()).FirstErr(); err != nil {
		t.Fatal(err)
	}
}

func seats(eventID string, states ...*bookingv1.SeatState) *bookingv1.SeatsChanged {
	return &bookingv1.SeatsChanged{EventId: eventID, Seats: states}
}

func seat(id, status string, version int64) *bookingv1.SeatState {
	return &bookingv1.SeatState{SeatId: id, Status: status, Version: version}
}

// warmUp waits until every client receives updates: tail readers start at the end of the topic,
// so a record produced before a reader has positioned itself would not be seen.
func warmUp(t *testing.T, producer *kgo.Client, topic, eventID string, clients ...*client) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for _, c := range clients {
		for {
			produce(t, producer, topic, seats(eventID, seat("warm-up", "available", 0)))
			select {
			case <-c.updates:
			case <-time.After(500 * time.Millisecond):
				if time.Now().After(deadline) {
					t.Fatal("replicas never started receiving seat events")
				}
				continue
			}
			break
		}
	}
	// Drain the extra warm-up updates.
	time.Sleep(300 * time.Millisecond)
	for _, c := range clients {
		for len(c.updates) > 0 {
			<-c.updates
		}
	}
}

// TestClientsOnAnyReplicaReceiveSeatUpdates is the Phase 5 exit criterion: two replicas, and a
// client on either receives the seat changes of its event — and only of its event — in order.
func TestClientsOnAnyReplicaReceiveSeatUpdates(t *testing.T) {
	topic := redpandatest.Unique("seat-events")
	if err := kafkax.EnsureTopics(t.Context(), cluster.Config("admin"), topic); err != nil {
		t.Fatal(err)
	}
	producer, err := kafkax.NewProducer(cluster.Config("producer"))
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Close()

	r1, r2 := startReplica(t, topic), startReplica(t, topic)
	event, other := uuid.NewString(), uuid.NewString()
	a, b := r1.connect(t, event), r2.connect(t, event)
	bystander := r1.connect(t, other)
	warmUp(t, producer, topic, event, a, b)

	s1, s2 := uuid.NewString(), uuid.NewString()
	produce(t, producer, topic, seats(event, seat(s1, "held", 1), seat(s2, "held", 1)))
	produce(t, producer, topic, seats(other, seat(uuid.NewString(), "held", 1)))
	produce(t, producer, topic, seats(event, seat(s1, "sold", 2), seat(s2, "sold", 2)))

	for name, c := range map[string]*client{"replica 1": a, "replica 2": b} {
		for i, want := range []string{"held", "sold"} {
			select {
			case u := <-c.updates:
				if u.Type != "seats_changed" || u.EventID != event || len(u.Seats) != 2 ||
					u.Seats[0].SeatID != s1 || u.Seats[0].Status != want || u.Seats[0].Version != int64(i+1) {
					t.Errorf("%s update %d = %+v, want both seats %s v%d", name, i, u, want, i+1)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: update %d never arrived", name, i)
			}
		}
	}
	select {
	case u := <-bystander.updates:
		if u.EventID != other {
			t.Errorf("a client of another event received %+v", u)
		}
	case <-time.After(5 * time.Second):
		t.Error("the bystander's own update never arrived")
	}
	select {
	case u := <-bystander.updates:
		t.Errorf("unexpected extra update for the bystander: %+v", u)
	case <-time.After(200 * time.Millisecond):
	}
}
