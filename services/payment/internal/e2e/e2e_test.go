// Package e2e tests the payment service end to end: a real gRPC server and client, a real
// PostgreSQL (testcontainers) and the mock bank over HTTP.
package e2e

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
	"github.com/huydevct/ticket-booking/pkg/admin"
	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/grpcx"
	"github.com/huydevct/ticket-booking/pkg/svcauth"
	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/config"
	"github.com/huydevct/ticket-booking/services/payment/internal/mockbank"
	"github.com/huydevct/ticket-booking/services/payment/internal/server"
	"github.com/huydevct/ticket-booking/services/payment/internal/testutil/pgtest"
)

var testDB *pgtest.DB

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping payment e2e tests in -short mode")
		os.Exit(0)
	}
	var err error
	if testDB, err = pgtest.Start(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// W3C propagator: events carry the trace of their command. Spans are recorded in memory; the
	// provider is set once (tracers taken earlier, like testDB's pgx tracer, follow only the first).
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	code := m.Run()
	testDB.Close()
	os.Exit(code)
}

var (
	spans      = tracetest.NewSpanRecorder()
	testSecret = strings.Repeat("e2e-internal-secret-", 3)
	discard    = slog.New(slog.DiscardHandler)
)

type options struct {
	faults          mockbank.Faults
	rand            func() float64
	attemptTimeout  time.Duration
	maxAttempts     int
	breakerThresh   int
	maxCallDuration time.Duration
}

type env struct {
	t          *testing.T
	clock      *clock.Manual
	bank       *mockbank.Bank
	srv        *server.Server
	client     paymentv1.PaymentServiceClient
	conn       *grpc.ClientConn
	reconciler *app.Reconciler
	addr       string
	bankURL    string
}

func newEnv(t *testing.T, o options) *env {
	t.Helper()
	ctx := context.Background()
	if err := testDB.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if o.attemptTimeout == 0 {
		o.attemptTimeout = 300 * time.Millisecond
	}
	if o.maxAttempts == 0 {
		o.maxAttempts = 4
	}
	if o.breakerThresh == 0 {
		o.breakerThresh = 1000
	}
	if o.maxCallDuration == 0 {
		o.maxCallDuration = 5 * time.Second
	}

	bank, err := mockbank.New(o.faults, discard, mockbank.WithRand(o.rand))
	if err != nil {
		t.Fatal(err)
	}
	bankSrv := httptest.NewServer(tracing.Handler(bank, "mockbank"))
	t.Cleanup(bankSrv.Close)

	cfg := config.Config{
		MaxCallDuration: o.maxCallDuration,
		Auth:            config.Auth{Secret: testSecret, AllowedCallers: []string{"booking"}},
		Bank: config.Bank{
			URL: bankSrv.URL, AttemptTimeout: o.attemptTimeout, MaxAttempts: o.maxAttempts,
			BackoffInitial: 5 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
			BreakerThreshold: o.breakerThresh, BreakerOpenTimeout: time.Minute,
		},
	}
	clk := clock.NewManual(time.Now().UTC().Truncate(time.Microsecond))
	srv, err := server.New(server.Deps{Config: cfg, Pool: testDB.Pool, Clock: clk, Logger: discard, Registry: admin.NewRegistry()})
	if err != nil {
		t.Fatal(err)
	}
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.GRPC.Serve(lis) }()
	t.Cleanup(srv.GRPC.Stop)

	e := &env{
		t: t, clock: clk, bank: bank, srv: srv, addr: lis.Addr().String(), bankURL: bankSrv.URL,
		reconciler: app.NewReconciler(srv.Service, app.ReconcilerConfig{
			PendingGrace: 30 * time.Second, AbandonAfter: time.Hour, Window: 24 * time.Hour, BatchSize: 100,
		}, discard),
	}
	e.conn = e.dial("booking", testSecret)
	e.client = paymentv1.NewPaymentServiceClient(e.conn)
	return e
}

// dial connects to the server as the given service, signing with the given secret.
func (e *env) dial(service, secret string) *grpc.ClientConn {
	e.t.Helper()
	signer, err := svcauth.NewSigner(svcauth.SignerConfig{Secret: []byte(secret), Service: service, Audience: "payment", TTL: time.Minute})
	if err != nil {
		e.t.Fatal(err)
	}
	conn, err := grpc.NewClient(e.addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(signer),
		grpc.WithUnaryInterceptor(grpcx.UnaryClientRequestID()),
		grpcx.ClientTracing(),
	)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// dialAnonymous connects without a service token.
func (e *env) dialAnonymous() *grpc.ClientConn {
	e.t.Helper()
	conn, err := grpc.NewClient(e.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// lateCharge charges directly at the bank, as if a request we had given up on arrived very late.
func lateCharge(t *testing.T, e *env, key string, amount int64) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.bankURL+"/v1/charges",
		strings.NewReader(fmt.Sprintf(`{"amount": %d, "currency": "VND"}`, amount)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("late charge: status %d", resp.StatusCode)
	}
}

func vnd(amount int64) *paymentv1.Money { return &paymentv1.Money{Amount: amount, Currency: "VND"} }

func (e *env) chargeReq(amount int64) *paymentv1.ChargeRequest {
	return &paymentv1.ChargeRequest{OrderId: uuid.NewString(), CustomerId: uuid.NewString(), Amount: vnd(amount)}
}

// ledger returns the entries booked for a payment as "kind:account:amount" strings.
func (e *env) ledger(paymentID string) []string {
	e.t.Helper()
	rows, err := testDB.Pool.Query(context.Background(), `
		SELECT t.kind, a.code, e.amount FROM ledger_entries e
		JOIN ledger_transactions t ON t.id = e.transaction_id
		JOIN ledger_accounts a ON a.id = e.account_id
		WHERE t.payment_id = $1 ORDER BY e.id`, paymentID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind, code string
		var amount int64
		if err := rows.Scan(&kind, &code, &amount); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s:%s:%d", kind, code, amount))
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

// balances returns the ledger balance of every account (VND).
func (e *env) balances() map[string]int64 {
	e.t.Helper()
	bs, err := e.srv.Service.Balances(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]int64{}
	for _, b := range bs {
		out[string(b.Code)] = b.Balance
	}
	return out
}

func (e *env) bankChargesFor(key string) int {
	n := 0
	for _, c := range e.bank.Charges() {
		if c.IdempotencyKey == key {
			n++
		}
	}
	return n
}
