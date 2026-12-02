// Package messaging translates between the payment use cases and the asynchronous contract with
// booking's checkout saga (proto/payment/v1/messages.proto): commands come in from Kafka, events go
// out through the transactional outbox.
package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/outbox"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
)

// Topics of the booking ↔ payment contract (same names as booking's messaging package; the
// contract itself is the proto file). Every message is keyed by order ID, so all messages of one
// order land in one partition and are handled in order.
const (
	TopicPaymentCommands = "payment.commands" // booking → payment
	TopicPaymentEvents   = "payment.events"   // payment → booking
)

// CommandsConsumerGroup is the consumer group of payment on TopicPaymentCommands.
const CommandsConsumerGroup = "payment-commands"

var (
	marshal   = protojson.MarshalOptions{UseProtoNames: true}
	unmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}
)

// TypeOf returns the message type written in the ce_type header: the full proto name.
func TypeOf(m proto.Message) string { return string(m.ProtoReflect().Descriptor().FullName()) }

// EventWriter implements app.PaymentEvents by writing to the outbox in the given transaction.
type EventWriter struct {
	writer outbox.Writer
	db     outbox.DBTX
}

// NewEventWriter binds an EventWriter to db (the transaction of the status change).
func NewEventWriter(w outbox.Writer, db outbox.DBTX) EventWriter {
	return EventWriter{writer: w, db: db}
}

// Publish implements app.PaymentEvents.
func (e EventWriter) Publish(ctx context.Context, p domain.Payment) error {
	m, err := EventOf(p)
	if err != nil {
		return err
	}
	payload, err := marshal.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode %s: %w", TypeOf(m), err)
	}
	return e.writer.Enqueue(ctx, e.db, outbox.Message{
		Topic: TopicPaymentEvents, Key: p.OrderID.String(), Type: TypeOf(m), Payload: payload,
	})
}

// EventOf returns the event announcing the status of a final payment.
func EventOf(p domain.Payment) (proto.Message, error) {
	amount := &paymentv1.Money{Amount: p.Amount.Amount, Currency: p.Amount.Currency}
	switch p.Status {
	case domain.PaymentSucceeded:
		return &paymentv1.PaymentSucceeded{OrderId: p.OrderID.String(), PaymentId: p.ID.String(), Amount: amount}, nil
	case domain.PaymentFailed:
		return &paymentv1.PaymentFailed{OrderId: p.OrderID.String(), PaymentId: p.ID.String(), Reason: p.FailureReason}, nil
	case domain.PaymentRefunded:
		return &paymentv1.PaymentRefunded{OrderId: p.OrderID.String(), PaymentId: p.ID.String(), Amount: amount}, nil
	case domain.PaymentPending:
	}
	return nil, fmt.Errorf("payment %s is %s: no event for a payment that is not final", p.ID, p.Status)
}

// CommandsHandler feeds booking's commands into the payment service.
//
// Error classification for the consumer: a command that can never succeed (malformed, invalid,
// conflicting with the existing payment) is permanent → dead-letter topic. Anything else (bank
// outcome unknown, database down, timeout) is retried through the retry topic.
func CommandsHandler(svc *app.Service, logger *slog.Logger) kafkax.Handler {
	return func(ctx context.Context, m kafkax.Message) error {
		var err error
		switch m.Type {
		case TypeOf(&paymentv1.ChargeRequested{}):
			var c paymentv1.ChargeRequested
			if err := unmarshal.Unmarshal(m.Payload, &c); err != nil {
				return kafkax.Permanent(fmt.Errorf("decode %s: %w", m.Type, err))
			}
			in, perr := chargeInput(c.GetOrderId(), c.GetCustomerId(), c.GetAmount())
			if perr != nil {
				return kafkax.Permanent(perr)
			}
			err = svc.HandleChargeRequested(ctx, in)
		case TypeOf(&paymentv1.RefundRequested{}):
			var c paymentv1.RefundRequested
			if err := unmarshal.Unmarshal(m.Payload, &c); err != nil {
				return kafkax.Permanent(fmt.Errorf("decode %s: %w", m.Type, err))
			}
			in, perr := chargeInput(c.GetOrderId(), c.GetCustomerId(), c.GetAmount())
			if perr != nil {
				return kafkax.Permanent(perr)
			}
			err = svc.HandleRefundRequested(ctx, app.RefundInput{
				OrderID: in.OrderID, CustomerID: in.CustomerID, Amount: in.Amount, Reason: c.GetReason(),
			})
		default:
			logger.DebugContext(ctx, "payment command type ignored", slog.String("type", m.Type))
			return nil
		}
		if errors.Is(err, domain.ErrValidation) || errors.Is(err, domain.ErrConflict) {
			return kafkax.Permanent(err)
		}
		return err
	}
}

func chargeInput(orderID, customerID string, amount *paymentv1.Money) (app.ChargeInput, error) {
	o, err := uuid.Parse(orderID)
	if err != nil {
		return app.ChargeInput{}, fmt.Errorf("invalid order_id %q", orderID)
	}
	c, err := uuid.Parse(customerID)
	if err != nil {
		return app.ChargeInput{}, fmt.Errorf("invalid customer_id %q", customerID)
	}
	m, err := domain.NewMoney(amount.GetAmount(), amount.GetCurrency())
	if err != nil {
		return app.ChargeInput{}, err
	}
	return app.ChargeInput{OrderID: o, CustomerID: c, Amount: m}, nil
}
