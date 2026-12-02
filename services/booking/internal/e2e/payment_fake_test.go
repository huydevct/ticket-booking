package e2e_test

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
	"github.com/huydevct/ticket-booking/pkg/grpcx"
	"github.com/huydevct/ticket-booking/pkg/svcauth"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/paymentgrpc"
)

var internalSecret = strings.Repeat("i", 32)

// fakePayments is an in-process payment service speaking the real gRPC protocol, so the e2e tests
// exercise booking's real client: service token, deadline propagation, retry policy.
// By default every charge succeeds; tests replace onCharge to script other outcomes.
type fakePayments struct {
	paymentv1.UnimplementedPaymentServiceServer

	mu       sync.Mutex
	charges  []*paymentv1.ChargeRequest
	refunds  []string
	paid     map[string]*paymentv1.Payment // by order ID
	onCharge func(ctx context.Context, req *paymentv1.ChargeRequest, call int) (*paymentv1.Payment, error)
	// observed per Charge call
	deadlines  []time.Duration // time left until the propagated deadline
	requestIDs []string
}

func (f *fakePayments) Charge(ctx context.Context, req *paymentv1.ChargeRequest) (*paymentv1.ChargeResponse, error) {
	f.mu.Lock()
	f.charges = append(f.charges, req)
	call := len(f.charges)
	if d, ok := ctx.Deadline(); ok {
		f.deadlines = append(f.deadlines, time.Until(d))
	}
	md, _ := metadata.FromIncomingContext(ctx)
	f.requestIDs = append(f.requestIDs, strings.Join(md.Get(grpcx.RequestIDHeader), ","))
	hook := f.onCharge
	f.mu.Unlock()

	var p *paymentv1.Payment
	var err error
	if hook != nil {
		p, err = hook(ctx, req, call)
	} else {
		p = f.payment(req, paymentv1.PaymentStatus_PAYMENT_STATUS_SUCCEEDED, "")
	}
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.paid[req.GetOrderId()] = p
	f.mu.Unlock()
	return &paymentv1.ChargeResponse{Payment: p}, nil
}

func (f *fakePayments) Refund(_ context.Context, req *paymentv1.RefundRequest) (*paymentv1.RefundResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refunds = append(f.refunds, req.GetOrderId())
	p, ok := f.paid[req.GetOrderId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "payment not found")
	}
	p.Status = paymentv1.PaymentStatus_PAYMENT_STATUS_REFUNDED
	return &paymentv1.RefundResponse{Payment: p}, nil
}

func (f *fakePayments) payment(req *paymentv1.ChargeRequest, st paymentv1.PaymentStatus, reason string) *paymentv1.Payment {
	return &paymentv1.Payment{
		Id: uuid.NewString(), OrderId: req.GetOrderId(), CustomerId: req.GetCustomerId(), Amount: req.GetAmount(),
		Status: st, FailureReason: reason,
	}
}

func (f *fakePayments) setOnCharge(h func(ctx context.Context, req *paymentv1.ChargeRequest, call int) (*paymentv1.Payment, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onCharge = h
}

func (f *fakePayments) snapshot() (charges []*paymentv1.ChargeRequest, refunds []string, deadlines []time.Duration, requestIDs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*paymentv1.ChargeRequest(nil), f.charges...), append([]string(nil), f.refunds...),
		append([]time.Duration(nil), f.deadlines...), append([]string(nil), f.requestIDs...)
}

// startFakePayments serves a fakePayments that requires booking's service token, and returns a
// connection made with booking's real client.
func startFakePayments(t *testing.T) (*fakePayments, *grpc.ClientConn) {
	t.Helper()
	verifier, err := svcauth.NewVerifier(svcauth.VerifierConfig{
		Secret: []byte(internalSecret), Audience: "payment", AllowedCallers: []string{"booking"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakePayments{paid: map[string]*paymentv1.Payment{}}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(grpcx.UnaryServerAuth(verifier)))
	paymentv1.RegisterPaymentServiceServer(srv, fake)
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	signer, err := svcauth.NewSigner(svcauth.SignerConfig{
		Secret: []byte(internalSecret), Service: "booking", Audience: "payment", TTL: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := paymentgrpc.Dial(lis.Addr().String(), signer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return fake, conn
}
