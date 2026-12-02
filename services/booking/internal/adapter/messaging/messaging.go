// Package messaging translates between the booking use cases and the asynchronous contract with the
// payment service (proto/payment/v1/messages.proto): commands go out through the transactional
// outbox, events come in from Kafka.
package messaging

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	bookingv1 "github.com/huydevct/ticket-booking/gen/go/booking/v1"
	paymentv1 "github.com/huydevct/ticket-booking/gen/go/payment/v1"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/outbox"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// Topics of the booking ↔ payment contract. Every message is keyed by order ID.
const (
	TopicPaymentCommands = "payment.commands" // booking → payment
	TopicPaymentEvents   = "payment.events"   // payment → booking
)

// SagaConsumerGroup is the consumer group of the saga on TopicPaymentEvents.
const SagaConsumerGroup = "booking-checkout-saga"

var (
	marshal   = protojson.MarshalOptions{UseProtoNames: true}
	unmarshal = protojson.UnmarshalOptions{DiscardUnknown: true} // newer producers may add fields
)

// TypeOf returns the message type written in the ce_type header: the full proto name.
func TypeOf(m proto.Message) string { return string(m.ProtoReflect().Descriptor().FullName()) }

// Encode turns a proto message into an outbox message with the given partition key
// (order ID for payment messages, event ID for seat events).
func Encode(topic string, key uuid.UUID, m proto.Message) (outbox.Message, error) {
	payload, err := marshal.Marshal(m)
	if err != nil {
		return outbox.Message{}, fmt.Errorf("encode %s: %w", TypeOf(m), err)
	}
	return outbox.Message{Topic: topic, Key: key.String(), Type: TypeOf(m), Payload: payload}, nil
}

// CommandWriter implements app.PaymentCommands by writing to the outbox in the given transaction.
type CommandWriter struct {
	writer outbox.Writer
	db     outbox.DBTX
}

// NewCommandWriter binds a CommandWriter to db (the transaction of the state change).
func NewCommandWriter(w outbox.Writer, db outbox.DBTX) CommandWriter {
	return CommandWriter{writer: w, db: db}
}

// RequestCharge implements app.PaymentCommands.
func (c CommandWriter) RequestCharge(ctx context.Context, o domain.Order) error {
	return c.send(ctx, o.ID, &paymentv1.ChargeRequested{
		OrderId: o.ID.String(), CustomerId: o.UserID.String(), Amount: money(o),
	})
}

// RequestRefund implements app.PaymentCommands.
func (c CommandWriter) RequestRefund(ctx context.Context, o domain.Order, reason string) error {
	return c.send(ctx, o.ID, &paymentv1.RefundRequested{
		OrderId: o.ID.String(), CustomerId: o.UserID.String(), Amount: money(o), Reason: reason,
	})
}

func (c CommandWriter) send(ctx context.Context, orderID uuid.UUID, m proto.Message) error {
	msg, err := Encode(TopicPaymentCommands, orderID, m)
	if err != nil {
		return err
	}
	return c.writer.Enqueue(ctx, c.db, msg)
}

func money(o domain.Order) *paymentv1.Money {
	return &paymentv1.Money{Amount: o.TotalAmount, Currency: o.Currency}
}

// DecodePaymentEvent decodes a message from TopicPaymentEvents. ok is false for event types the
// saga does not care about (ignored, for forward compatibility). Malformed messages return a
// permanent error: retrying cannot fix them.
func DecodePaymentEvent(m kafkax.Message) (ev app.PaymentEvent, ok bool, err error) {
	var orderID string
	switch m.Type {
	case TypeOf(&paymentv1.PaymentSucceeded{}):
		var e paymentv1.PaymentSucceeded
		err = unmarshal.Unmarshal(m.Payload, &e)
		orderID, ev = e.GetOrderId(), app.PaymentEvent{Outcome: app.OutcomeSucceeded, PaymentID: e.GetPaymentId()}
	case TypeOf(&paymentv1.PaymentFailed{}):
		var e paymentv1.PaymentFailed
		err = unmarshal.Unmarshal(m.Payload, &e)
		orderID, ev = e.GetOrderId(), app.PaymentEvent{Outcome: app.OutcomeFailed, PaymentID: e.GetPaymentId(), Reason: e.GetReason()}
	case TypeOf(&paymentv1.PaymentRefunded{}):
		var e paymentv1.PaymentRefunded
		err = unmarshal.Unmarshal(m.Payload, &e)
		orderID, ev = e.GetOrderId(), app.PaymentEvent{Outcome: app.OutcomeRefunded, PaymentID: e.GetPaymentId()}
	default:
		return app.PaymentEvent{}, false, nil
	}
	if err != nil {
		return app.PaymentEvent{}, false, kafkax.Permanent(fmt.Errorf("decode %s: %w", m.Type, err))
	}
	if ev.OrderID, err = uuid.Parse(orderID); err != nil {
		return app.PaymentEvent{}, false, kafkax.Permanent(fmt.Errorf("%s: invalid order_id %q", m.Type, orderID))
	}
	if m.ID == "" {
		return app.PaymentEvent{}, false, kafkax.Permanent(fmt.Errorf("%s: message without an ID", m.Type))
	}
	ev.MessageID = m.ID
	return ev, true, nil
}

// PaymentEventsHandler feeds payment events into the saga.
func PaymentEventsHandler(saga *app.SagaService, logger *slog.Logger) kafkax.Handler {
	return func(ctx context.Context, m kafkax.Message) error {
		ev, ok, err := DecodePaymentEvent(m)
		if err != nil {
			return err
		}
		if !ok {
			logger.DebugContext(ctx, "payment event type ignored", slog.String("type", m.Type))
			return nil
		}
		return saga.HandlePaymentEvent(ctx, ev)
	}
}

// ---- seat events (booking → realtime) ----

// TopicSeatEvents carries booking.v1.SeatsChanged, keyed by event ID.
const TopicSeatEvents = "booking.seat-events"

// SeatEventWriter publishes seat status changes through the outbox of the given transaction.
type SeatEventWriter struct {
	writer outbox.Writer
	db     outbox.DBTX
}

// NewSeatEventWriter binds a SeatEventWriter to db (the transaction that changed the seats).
func NewSeatEventWriter(w outbox.Writer, db outbox.DBTX) SeatEventWriter {
	return SeatEventWriter{writer: w, db: db}
}

// Publish writes one SeatsChanged message per event (a transaction normally touches one event).
func (s SeatEventWriter) Publish(ctx context.Context, changes []domain.SeatState) error {
	if len(changes) == 0 {
		return nil
	}
	byEvent := map[uuid.UUID]*bookingv1.SeatsChanged{}
	var order []uuid.UUID
	for _, c := range changes {
		m, ok := byEvent[c.EventID]
		if !ok {
			m = &bookingv1.SeatsChanged{EventId: c.EventID.String()}
			byEvent[c.EventID] = m
			order = append(order, c.EventID)
		}
		m.Seats = append(m.Seats, &bookingv1.SeatState{SeatId: c.SeatID.String(), Status: string(c.Status), Version: c.Version})
	}
	msgs := make([]outbox.Message, 0, len(order))
	for _, eventID := range order {
		msg, err := Encode(TopicSeatEvents, eventID, byEvent[eventID])
		if err != nil {
			return err
		}
		msgs = append(msgs, msg)
	}
	return s.writer.Enqueue(ctx, s.db, msgs...)
}
