// Command wsfanout measures what N WebSocket connections cost the realtime service and how fast
// one seat update reaches all of them (docs/development.md § Realtime load test, ADR-0013).
//
// It starts dist/realtime-api (make build-bin SERVICE=realtime) against the local Redpanda,
// opens N connections watching one event, reads the server's /metrics (goroutines, heap, RSS),
// publishes one SeatsChanged to Kafka and records when each client receives it.
//
//	make ws-fanout ARGS="-conns 10000"
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protojson"

	bookingv1 "github.com/huydevct/ticket-booking/gen/go/booking/v1"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
)

func main() {
	root := flag.String("root", "../..", "repository root (for dist/realtime-api)")
	conns := flag.Int("conns", 10000, "WebSocket connections to open")
	dialers := flag.Int("dialers", 200, "concurrent dials")
	brokers := flag.String("brokers", "localhost:19092", "Kafka brokers")
	port := flag.Int("port", 18085, "port for the realtime service under test")
	flag.Parse()
	if err := run(*root, *conns, *dialers, strings.Split(*brokers, ","), *port); err != nil {
		log.Fatal(err)
	}
}

func run(root string, n, dialers int, brokers []string, port int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	topic := fmt.Sprintf("wsfanout-%d", time.Now().Unix())
	kcfg := kafkax.Config{Brokers: brokers, ClientID: "wsfanout", Partitions: 3, ReplicationFactor: 1}
	if err := kafkax.EnsureTopics(ctx, kcfg, topic); err != nil {
		return fmt.Errorf("is Redpanda running (make up)? %w", err)
	}
	admin := fmt.Sprintf("http://localhost:%d", port+1000)
	stop, err := startServer(ctx, root, brokers, topic, port, port+1000, n)
	if err != nil {
		return err
	}
	defer stop()

	base := scrape(ctx, admin)
	fmt.Printf("server idle:            goroutines %6.0f  heap in use %7.1f MiB  RSS %7.1f MiB\n",
		base["go_goroutines"], mib(base["go_memstats_heap_inuse_bytes"]), mib(base["process_resident_memory_bytes"]))

	event := uuid.NewString()
	url := fmt.Sprintf("ws://localhost:%d/v1/events/%s/seats/live", port, event)
	clients, dialTime, err := dialAll(ctx, url, n, dialers)
	defer func() {
		for _, c := range clients {
			_ = c.conn.CloseNow()
		}
	}()
	if err != nil {
		return err
	}
	time.Sleep(2 * time.Second) // let the server settle (GC, buffers)
	loaded := scrape(ctx, admin)
	fmt.Printf("server with %5d conns: goroutines %6.0f  heap in use %7.1f MiB  RSS %7.1f MiB  (dialled in %v)\n",
		n, loaded["go_goroutines"], mib(loaded["go_memstats_heap_inuse_bytes"]), mib(loaded["process_resident_memory_bytes"]),
		dialTime.Round(time.Millisecond))
	per := func(k string) float64 { return (loaded[k] - base[k]) / float64(n) }
	fmt.Printf("per connection:         goroutines %6.2f  heap %7.1f KiB  RSS %7.1f KiB\n",
		per("go_goroutines"), per("go_memstats_heap_inuse_bytes")/1024, per("process_resident_memory_bytes")/1024)

	// One update, fanned out to every client.
	producer, err := kafkax.NewProducer(kcfg)
	if err != nil {
		return err
	}
	defer producer.Close()
	if err := waitForFeed(ctx, producer, topic, event, clients[0]); err != nil {
		return err
	}
	for _, c := range clients { // drop the warm-up notifications
		for len(c.got) > 0 {
			<-c.got
		}
	}
	start := time.Now()
	if err := produce(ctx, producer, topic, event, "the-update"); err != nil {
		return err
	}
	lat := make([]time.Duration, 0, n)
	timeout := time.After(30 * time.Second)
	for _, c := range clients {
		select {
		case at := <-c.got:
			for at.IsZero() { // a late warm-up
				at = <-c.got
			}
			lat = append(lat, at.Sub(start))
		case <-timeout:
			return fmt.Errorf("only %d of %d clients received the update within 30s", len(lat), n)
		}
	}
	slices.Sort(lat)
	q := func(p float64) time.Duration { return lat[int(float64(len(lat)-1)*p)].Round(time.Microsecond) }
	fmt.Printf("fan-out of 1 update:    p50 %v  p99 %v  max %v  (Kafka produce → every client)\n", q(0.5), q(0.99), q(1))
	return nil
}

func mib(b float64) float64 { return b / (1 << 20) }

type client struct {
	conn *websocket.Conn
	got  chan time.Time
}

func dialAll(ctx context.Context, url string, n, workers int) ([]*client, time.Duration, error) {
	clients := make([]*client, n)
	var next atomic.Int64
	var firstErr error
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := time.Now()
	for range workers {
		wg.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				c, err := dial(ctx, url)
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("connection %d: %w", i, err)
					}
					mu.Unlock()
					return
				}
				clients[i] = c
			}
		})
	}
	wg.Wait()
	out := slices.DeleteFunc(clients, func(c *client) bool { return c == nil })
	return out, time.Since(start), firstErr
}

func dial(ctx context.Context, url string) (*client, error) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dctx, url, nil) //nolint:bodyclose // coder/websocket: never needs closing
	if err != nil {
		return nil, err
	}
	if _, _, err := conn.Read(dctx); err != nil { // "subscribed"
		_ = conn.CloseNow()
		return nil, err
	}
	c := &client{conn: conn, got: make(chan time.Time, 16)}
	go func() {
		for {
			_, data, err := conn.Read(ctx) // ends with the run (or when the connection closes)
			if err != nil {
				return
			}
			if strings.Contains(string(data), "the-update") {
				c.got <- time.Now()
			} else {
				select {
				case c.got <- time.Time{}: // warm-up
				default:
				}
			}
		}
	}()
	return c, nil
}

// waitForFeed makes sure the server's tail reader is positioned before measuring.
func waitForFeed(ctx context.Context, p *kgo.Client, topic, event string, c *client) error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if err := produce(ctx, p, topic, event, "warm-up"); err != nil {
			return err
		}
		select {
		case <-c.got:
			time.Sleep(time.Second) // let every client get its warm-up, then drain
			return nil
		case <-time.After(500 * time.Millisecond):
		}
	}
	return errors.New("the server never received seat events")
}

func produce(ctx context.Context, p *kgo.Client, topic, event, seatID string) error {
	payload, err := protojson.Marshal(&bookingv1.SeatsChanged{
		EventId: event, Seats: []*bookingv1.SeatState{{SeatId: seatID, Status: "held", Version: 1}},
	})
	if err != nil {
		return err
	}
	m := kafkax.Message{
		ID: uuid.NewString(), Type: "booking.v1.SeatsChanged", Source: "wsfanout", Time: time.Now(),
		Topic: topic, Key: event, ContentType: kafkax.ContentTypeJSON, Payload: payload,
	}
	return p.ProduceSync(ctx, m.Record()).FirstErr()
}

func startServer(ctx context.Context, root string, brokers []string, topic string, port, adminPort, n int) (func(), error) {
	bin := filepath.Join(root, "dist", "realtime-api")
	if _, err := os.Stat(bin); err != nil {
		return nil, fmt.Errorf("%s missing — run: make build-bin SERVICE=realtime", bin)
	}
	cmd := exec.CommandContext(ctx, bin) //nolint:gosec // our own binary
	cmd.Env = append(os.Environ(),
		"KAFKA_BROKERS="+strings.Join(brokers, ","), "SEAT_EVENTS_TOPIC="+topic, "LOG_LEVEL=warn",
		"HTTP_ADDR=:"+strconv.Itoa(port), "ADMIN_ADDR=:"+strconv.Itoa(adminPort),
		"WS_MAX_CONNECTIONS="+strconv.Itoa(n+100),
	)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	stop := func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if scrape(ctx, fmt.Sprintf("http://localhost:%d", adminPort)) != nil {
			return stop, nil
		}
		if time.Now().After(deadline) {
			stop()
			return nil, errors.New("realtime did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// scrape returns the unlabelled metrics of a Prometheus text endpoint (nil if unreachable).
func scrape(ctx context.Context, base string) map[string]float64 {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/metrics", nil)
	if err != nil {
		return nil
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = res.Body.Close() }()
	out := map[string]float64{}
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") || strings.Contains(line, "{") {
			continue
		}
		name, val, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			out[name] = f
		}
	}
	return out
}
