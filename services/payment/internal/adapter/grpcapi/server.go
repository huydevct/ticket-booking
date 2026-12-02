// Package grpcapi exposes the payment use cases as the payment.v1.PaymentService gRPC API.
package grpcapi

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
)

// Server implements paymentv1.PaymentServiceServer.
type Server struct {
	paymentv1.UnimplementedPaymentServiceServer
	svc    *app.Service
	logger *slog.Logger
}

// New returns the gRPC API backed by svc.
func New(svc *app.Service, logger *slog.Logger) *Server {
	return &Server{svc: svc, logger: logger}
}

// Charge implements paymentv1.PaymentServiceServer.
func (s *Server) Charge(ctx context.Context, req *paymentv1.ChargeRequest) (*paymentv1.ChargeResponse, error) {
	orderID, err1 := parseID("order_id", req.GetOrderId())
	customerID, err2 := parseID("customer_id", req.GetCustomerId())
	if err := errors.Join(err1, err2); err != nil {
		return nil, s.toStatus(ctx, err)
	}
	amount, err := domain.NewMoney(req.GetAmount().GetAmount(), req.GetAmount().GetCurrency())
	if err != nil {
		return nil, s.toStatus(ctx, err)
	}
	p, err := s.svc.Charge(ctx, app.ChargeInput{OrderID: orderID, CustomerID: customerID, Amount: amount})
	if err != nil {
		return nil, s.toStatus(ctx, err)
	}
	return &paymentv1.ChargeResponse{Payment: toProto(&p)}, nil
}

// Refund implements paymentv1.PaymentServiceServer.
func (s *Server) Refund(ctx context.Context, req *paymentv1.RefundRequest) (*paymentv1.RefundResponse, error) {
	orderID, err := parseID("order_id", req.GetOrderId())
	if err != nil {
		return nil, s.toStatus(ctx, err)
	}
	p, err := s.svc.Refund(ctx, orderID)
	if err != nil {
		return nil, s.toStatus(ctx, err)
	}
	return &paymentv1.RefundResponse{Payment: toProto(&p)}, nil
}

// GetPayment implements paymentv1.PaymentServiceServer.
func (s *Server) GetPayment(ctx context.Context, req *paymentv1.GetPaymentRequest) (*paymentv1.GetPaymentResponse, error) {
	orderID, err := parseID("order_id", req.GetOrderId())
	if err != nil {
		return nil, s.toStatus(ctx, err)
	}
	p, err := s.svc.GetByOrder(ctx, orderID)
	if err != nil {
		return nil, s.toStatus(ctx, err)
	}
	return &paymentv1.GetPaymentResponse{Payment: toProto(&p)}, nil
}

func parseID(field, s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, domain.Invalid(field + ": must be a UUID")
	}
	return id, nil
}

// PushbackHeader is the gRPC retry pushback trailer. A negative value tells a client that
// uses gRPC's built-in retry policy NOT to retry this call.
const PushbackHeader = "grpc-retry-pushback-ms"

// toStatus maps application errors to gRPC status codes. Internal details are logged, never returned.
func (s *Server) toStatus(ctx context.Context, err error) error {
	var derr *domain.Error
	switch {
	case errors.As(err, &derr):
		switch derr.Kind {
		case domain.KindValidation:
			return status.Error(codes.InvalidArgument, derr.Message)
		case domain.KindNotFound:
			return status.Error(codes.NotFound, derr.Message)
		case domain.KindConflict:
			return status.Error(codes.FailedPrecondition, derr.Message)
		}
	case errors.Is(err, app.ErrOutcomeUnknown):
		// We already retried the bank (with backoff) and/or the circuit is open. If the caller's
		// gRPC client retried too, attempts would multiply at every layer (3 × 4 = 12 bank calls)
		// right when the bank is struggling. Pushback -1 disables the client's automatic retry;
		// the caller decides when to try again (e.g. the user presses "pay" again).
		_ = grpc.SetTrailer(ctx, metadata.Pairs(PushbackHeader, "-1"))
		return status.Error(codes.Unavailable, "the bank is unavailable; the payment is pending — retry later")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "the payment did not complete in time; it is pending — retry later")
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "the call was cancelled")
	}
	s.logger.ErrorContext(ctx, "payment call failed", slog.Any("error", err))
	return status.Error(codes.Internal, "internal error")
}

var statusToProto = map[domain.PaymentStatus]paymentv1.PaymentStatus{
	domain.PaymentPending:   paymentv1.PaymentStatus_PAYMENT_STATUS_PENDING,
	domain.PaymentSucceeded: paymentv1.PaymentStatus_PAYMENT_STATUS_SUCCEEDED,
	domain.PaymentFailed:    paymentv1.PaymentStatus_PAYMENT_STATUS_FAILED,
	domain.PaymentRefunded:  paymentv1.PaymentStatus_PAYMENT_STATUS_REFUNDED,
}

func toProto(p *domain.Payment) *paymentv1.Payment {
	return &paymentv1.Payment{
		Id:            p.ID.String(),
		OrderId:       p.OrderID.String(),
		CustomerId:    p.CustomerID.String(),
		Amount:        &paymentv1.Money{Amount: p.Amount.Amount, Currency: p.Amount.Currency},
		Status:        statusToProto[p.Status],
		FailureReason: p.FailureReason,
		CreatedAt:     timestamppb.New(p.CreatedAt),
		UpdatedAt:     timestamppb.New(p.UpdatedAt),
	}
}
