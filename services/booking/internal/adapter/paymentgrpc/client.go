// Package paymentgrpc is the gRPC client of the payment service. It implements app.PaymentGateway.
package paymentgrpc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
	"github.com/huydevct/ticket-booking/pkg/grpcx"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
)

// serviceConfig enables gRPC's built-in retries for the payment service.
//
// Only UNAVAILABLE is retried — and the payment service answers its own "bank unavailable" with
// the trailer grpc-retry-pushback-ms: -1, which tells this client NOT to retry. What remains are
// transport-level failures (payment pod restarting, connection reset before the call was
// processed), where a quick retry helps. Retries are safe anyway: Charge is idempotent per order.
//
// retryThrottling stops retrying altogether when too many calls fail (token bucket), so a broken
// payment service does not get 3x the traffic.
const serviceConfig = `{
  "loadBalancingConfig": [{"round_robin": {}}],
  "methodConfig": [{
    "name": [{"service": "payment.v1.PaymentService"}],
    "retryPolicy": {
      "maxAttempts": 3,
      "initialBackoff": "0.1s",
      "maxBackoff": "1s",
      "backoffMultiplier": 2,
      "retryableStatusCodes": ["UNAVAILABLE"]
    }
  }],
  "retryThrottling": {"maxTokens": 10, "tokenRatio": 0.1}
}`

// Dial creates a connection to the payment service. The connection is lazy: nothing is sent
// until the first call, so booking starts even if payment is down.
func Dial(addr string, creds credentials.PerRPCCredentials) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(addr,
		// Plaintext inside the cluster; the service token authenticates the caller.
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(creds),
		grpc.WithChainUnaryInterceptor(grpcx.UnaryClientRequestID()),
		grpc.WithDefaultServiceConfig(serviceConfig),
	)
	if err != nil {
		return nil, fmt.Errorf("dial payment service %s: %w", addr, err)
	}
	return conn, nil
}

// Client implements app.PaymentGateway.
type Client struct {
	c       paymentv1.PaymentServiceClient
	timeout time.Duration
}

// New returns a Client. timeout bounds every call (the deadline is propagated to the payment
// service, which uses what is left of it for the bank).
func New(conn grpc.ClientConnInterface, timeout time.Duration) *Client {
	return &Client{c: paymentv1.NewPaymentServiceClient(conn), timeout: timeout}
}

// Charge implements app.PaymentGateway.
func (c *Client) Charge(ctx context.Context, req app.ChargeRequest) (app.PaymentResult, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	resp, err := c.c.Charge(ctx, &paymentv1.ChargeRequest{
		OrderId:    req.OrderID.String(),
		CustomerId: req.CustomerID.String(),
		Amount:     &paymentv1.Money{Amount: req.Amount, Currency: req.Currency},
	})
	if err != nil {
		return app.PaymentResult{}, mapErr("charge", err)
	}
	return toResult(resp.GetPayment())
}

// Refund implements app.PaymentGateway.
func (c *Client) Refund(ctx context.Context, orderID uuid.UUID) (app.PaymentResult, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	resp, err := c.c.Refund(ctx, &paymentv1.RefundRequest{OrderId: orderID.String()})
	if err != nil {
		return app.PaymentResult{}, mapErr("refund", err)
	}
	return toResult(resp.GetPayment())
}

func mapErr(op string, err error) error {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted, codes.Canceled:
		return fmt.Errorf("%w: %s: %w", app.ErrPaymentUnavailable, op, err)
	default:
		return fmt.Errorf("payment %s: %w", op, err)
	}
}

func toResult(p *paymentv1.Payment) (app.PaymentResult, error) {
	res := app.PaymentResult{PaymentID: p.GetId(), FailureReason: p.GetFailureReason()}
	switch p.GetStatus() {
	case paymentv1.PaymentStatus_PAYMENT_STATUS_PENDING:
		res.Status = app.PaymentPending
	case paymentv1.PaymentStatus_PAYMENT_STATUS_SUCCEEDED:
		res.Status = app.PaymentSucceeded
	case paymentv1.PaymentStatus_PAYMENT_STATUS_FAILED:
		res.Status = app.PaymentFailed
	case paymentv1.PaymentStatus_PAYMENT_STATUS_REFUNDED:
		res.Status = app.PaymentRefunded
	case paymentv1.PaymentStatus_PAYMENT_STATUS_UNSPECIFIED:
		return app.PaymentResult{}, errors.New("payment service returned no status")
	default:
		return app.PaymentResult{}, fmt.Errorf("payment service returned unknown status %v", p.GetStatus())
	}
	return res, nil
}
