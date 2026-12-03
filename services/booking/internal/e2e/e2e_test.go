// Package e2e_test exercises the whole booking API over HTTP against a real PostgreSQL,
// and validates every response against api/openapi.yaml (contract test).
package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/prometheus/client_golang/prometheus"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"go.opentelemetry.io/otel/propagation"

	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/testkit/redpandatest"
	"github.com/huydevct/ticket-booking/services/booking/api"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/authn"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/config"
	"github.com/huydevct/ticket-booking/services/booking/internal/server"
	"github.com/huydevct/ticket-booking/services/booking/internal/testutil/pgtest"
	"github.com/huydevct/ticket-booking/services/booking/internal/testutil/vktest"
)

var (
	testDB     *pgtest.DB
	testValkey *vktest.Server
	testKafka  *redpandatest.Cluster
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping e2e tests in -short mode")
		os.Exit(0)
	}
	var err error
	if testDB, err = pgtest.Start(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if testValkey, err = vktest.Start(context.Background()); err != nil {
		testDB.Close()
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if testKafka, err = redpandatest.Start(context.Background()); err != nil {
		testValkey.Close()
		testDB.Close()
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// Record every span in memory so tests can look at the trace of a request. Set the provider
	// once: tracers taken before the first SetTracerProvider (the pgx tracer of testDB) follow only
	// that first provider.
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	code := m.Run()
	testKafka.Close()
	testValkey.Close()
	testDB.Close()
	os.Exit(code)
}

// spans holds every span ended by the app during the tests.
var spans = tracetest.NewSpanRecorder()

// t0 is "now" for every test; events are scheduled relative to it.
var t0 = time.Date(2030, 1, 1, 9, 0, 0, 0, time.UTC)

type env struct {
	t        *testing.T
	url      string
	clock    *clock.Manual
	srv      *server.Server
	worker   *server.Worker
	router   routers.Router
	payments *paymentStatuses
	metrics  *prometheus.Registry
}

// sagaCfg is the checkout saga configuration of the tests.
var sagaCfg = config.Saga{StepTimeout: 30 * time.Second, MaxAttempts: 3}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWithStrategy(t, app.StrategyConditional)
}

// newEnvWithStrategy starts the app with the given seat hold strategy on an empty database.
func newEnvWithStrategy(t *testing.T, strategy string) *env {
	t.Helper()
	return newEnvWith(t, func(c *config.Config) { c.Orders.HoldStrategy = strategy })
}

// newEnvWith starts the API with the test configuration changed by mod.
func newEnvWith(t *testing.T, mod func(*config.Config)) *env {
	t.Helper()
	if err := testDB.Reset(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := testValkey.Client.FlushAll(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
	clk := clock.NewManual(t0)
	cfg := config.Config{
		DocsEnabled: true,
		Auth: config.Auth{
			JWTSecret:       strings.Repeat("k", 32),
			JWTIssuer:       "ticket-booking",
			JWTAudience:     "ticket-booking-api",
			AccessTokenTTL:  15 * time.Minute,
			RefreshTokenTTL: 24 * time.Hour,
		},
		Orders:      config.Orders{HoldStrategy: app.StrategyConditional, HoldTTL: 10 * time.Minute, SeatLockTTL: 5 * time.Second},
		Saga:        sagaCfg,
		WaitingRoom: config.WaitingRoom{Batch: 2, Interval: time.Second, AdmissionTTL: 10 * time.Minute},
		// RateLimit stays disabled: tests drive many requests per user. flashsale_test enables it.
	}
	mod(&cfg)
	reg := prometheus.NewRegistry()
	srv, err := server.New(server.Deps{
		Registry: reg,
		Config:   cfg, Pool: testDB.Pool, Valkey: testValkey.Client, Clock: clk,
		Logger:         slog.New(slog.DiscardHandler),
		PasswordParams: authn.Argon2idParams{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler)
	t.Cleanup(ts.Close)

	doc, err := openapi3.NewLoader().LoadFromData(api.OpenAPI)
	if err != nil {
		t.Fatalf("load openapi: %v", err)
	}
	if err := doc.Validate(t.Context()); err != nil {
		t.Fatalf("openapi.yaml is invalid: %v", err)
	}
	doc.Servers = openapi3.Servers{{URL: ts.URL}}
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		t.Fatal(err)
	}
	payments := &paymentStatuses{}
	worker, err := server.NewWorker(server.WorkerDeps{
		Config: config.Worker{
			Interval: time.Second, BatchSize: 100, Saga: sagaCfg,
			Kafka:  config.Kafka{Brokers: testKafka.Brokers, Partitions: 3, ConsumerMaxAttempts: 3, ConsumerRetryDelay: 200 * time.Millisecond},
			Outbox: config.Outbox{PollInterval: 20 * time.Millisecond, BatchSize: 100},
		},
		Pool: testDB.Pool, Producer: noProducer{}, Payments: payments, Clock: clk,
		Logger: testLogger(), Registry: prometheus.NewRegistry(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, url: ts.URL, clock: clk, srv: srv, worker: worker, router: router, payments: payments, metrics: reg}
}

// testLogger shows the app's logs with -v only.
func testLogger() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.DiscardHandler)
}

type response struct {
	status int
	header http.Header
	body   []byte
	close  bool // the server answered "Connection: close" (Go moves that header into Response.Close)
}

func (r response) json(t *testing.T, dst any) {
	t.Helper()
	if err := json.Unmarshal(r.body, dst); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

// problem decodes an RFC 9457 body.
func (r response) problem(t *testing.T) map[string]any {
	t.Helper()
	if ct := r.header.Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("error content-type = %q, body %s", ct, r.body)
	}
	var p map[string]any
	r.json(t, &p)
	return p
}

type opt func(*http.Request)

func bearer(token string) opt {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func header(k, v string) opt { return func(r *http.Request) { r.Header.Set(k, v) } }

// do sends a request. body may be nil, a string (sent raw) or a value encoded as JSON.
// Every response to a documented route is validated against the OpenAPI spec.
func (e *env) do(method, path string, body any, opts ...opt) response {
	e.t.Helper()
	var raw []byte
	switch b := body.(type) {
	case nil:
	case string:
		raw = []byte(b)
	default:
		var err error
		if raw, err = json.Marshal(b); err != nil {
			e.t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.url+path, bytes.NewReader(raw))
	if err != nil {
		e.t.Fatal(err)
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, o := range opts {
		o(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	resBody, err := io.ReadAll(res.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	e.validate(req, res, resBody)
	return response{status: res.StatusCode, header: res.Header, body: resBody, close: res.Close}
}

func (e *env) validate(req *http.Request, res *http.Response, body []byte) {
	e.t.Helper()
	route, params, err := e.router.FindRoute(req)
	if err != nil {
		return // undocumented route (e.g. /docs): nothing to validate against
	}
	in := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{
			Request: req, PathParams: params, Route: route,
			Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
		},
		Status: res.StatusCode,
		Header: res.Header,
		Body:   io.NopCloser(bytes.NewReader(body)),
		Options: &openapi3filter.Options{
			IncludeResponseStatus: true, // undocumented status codes fail the test
		},
	}
	if err := openapi3filter.ValidateResponse(e.t.Context(), in); err != nil {
		e.t.Errorf("%s %s -> %d does not match openapi.yaml: %v\nbody: %s", req.Method, req.URL.Path, res.StatusCode, err, body)
	}
}

func expectStatus(t *testing.T, r response, want int) {
	t.Helper()
	if r.status != want {
		t.Fatalf("status = %d, want %d; body: %s", r.status, want, r.body)
	}
}

// ---- helpers for common flows ----

type tokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

func (e *env) register(email string) {
	e.t.Helper()
	expectStatus(e.t, e.do(http.MethodPost, "/v1/auth/register", map[string]string{"email": email, "password": "s3cret-passw0rd"}), http.StatusCreated)
}

func (e *env) login(email string) tokenPair {
	e.t.Helper()
	r := e.do(http.MethodPost, "/v1/auth/login", map[string]string{"email": email, "password": "s3cret-passw0rd"})
	expectStatus(e.t, r, http.StatusOK)
	var p tokenPair
	r.json(e.t, &p)
	return p
}

// admin registers an account, promotes it with SQL (as `make promote-admin` does) and logs in.
func (e *env) admin() string {
	e.t.Helper()
	e.register("admin@example.com")
	if _, err := testDB.Pool.Exec(e.t.Context(), `UPDATE users SET role = 'admin' WHERE email = 'admin@example.com'`); err != nil {
		e.t.Fatal(err)
	}
	return e.login("admin@example.com").AccessToken
}

type idBody struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

func (e *env) createVenue(token string) string {
	e.t.Helper()
	r := e.do(http.MethodPost, "/v1/venues", map[string]string{"name": "Hoa Binh Theater", "address": "240 Ba Thang Hai"}, bearer(token))
	expectStatus(e.t, r, http.StatusCreated)
	var v idBody
	r.json(e.t, &v)
	return v.ID
}

func (e *env) createEvent(token, venueID string, startsIn time.Duration) string {
	e.t.Helper()
	start := t0.Add(startsIn)
	r := e.do(http.MethodPost, "/v1/events", map[string]any{
		"venue_id": venueID, "currency": "vnd", "name": "Rock Night",
		"starts_at": start, "ends_at": start.Add(3 * time.Hour),
	}, bearer(token))
	expectStatus(e.t, r, http.StatusCreated)
	var ev idBody
	r.json(e.t, &ev)
	return ev.ID
}

func seatRows(from, to int) map[string]any {
	return map[string]any{"rows": []map[string]any{{"section": "A", "row": "1", "from": from, "to": to, "price": 500000}}}
}
