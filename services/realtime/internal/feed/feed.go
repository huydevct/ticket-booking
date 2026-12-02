// Package feed reads seat events from Kafka and hands them to the hub.
//
// Every replica of the realtime service reads every partition of the topic itself (a tail reader,
// no consumer group): a browser may be connected to any replica, so every replica needs every
// event. Nothing is committed — after a restart the replica continues from the latest record, and
// its clients (whose connections were cut) reload the seat map anyway (ADR-0013).
package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protojson"

	bookingv1 "github.com/huydevct/ticket-booking/gen/go/booking/v1"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
)

// TypeSeatsChanged is the CloudEvents type of the records the feed understands.
const TypeSeatsChanged = "booking.v1.SeatsChanged"

// Update is the JSON message pushed to clients.
type Update struct {
	Type    string      `json:"type"` // always "seats_changed"
	EventID string      `json:"event_id"`
	Seats   []SeatState `json:"seats"`
}

// SeatState is the new state of one seat. Apply it only if Version is higher than what you have.
type SeatState struct {
	SeatID  string `json:"seat_id"`
	Status  string `json:"status"`
	Version int64  `json:"version"`
}

// Publisher receives encoded updates (the hub).
type Publisher interface {
	Publish(topic string, msg []byte) int
}

// Metrics observes the feed.
type Metrics interface {
	// Record counts a consumed record: outcome is "published", "ignored" or "invalid".
	Record(outcome string)
	// Delay observes the time from the record's creation (outbox → Kafka) to its fan-out.
	Delay(d time.Duration)
}

// Feed pumps records from Kafka into a Publisher.
type Feed struct {
	client  *kgo.Client
	pub     Publisher
	logger  *slog.Logger
	metrics Metrics
	now     func() time.Time
}

// New returns a feed reading from client (see kafkax.NewTailReader).
func New(client *kgo.Client, pub Publisher, logger *slog.Logger, metrics Metrics) *Feed {
	return &Feed{client: client, pub: pub, logger: logger, metrics: metrics, now: time.Now}
}

// Run reads until ctx is cancelled. Broker errors are logged; franz-go keeps retrying on its own.
func (f *Feed) Run(ctx context.Context) {
	for {
		fetches := f.client.PollFetches(ctx)
		if ctx.Err() != nil || fetches.IsClientClosed() {
			return
		}
		fetches.EachError(func(topic string, partition int32, err error) {
			if !errors.Is(err, context.Canceled) {
				f.logger.WarnContext(ctx, "seat events fetch failed",
					slog.String("topic", topic), slog.Int("partition", int(partition)), slog.Any("error", err))
			}
		})
		fetches.EachRecord(func(r *kgo.Record) { f.handle(ctx, r) })
	}
}

func (f *Feed) handle(ctx context.Context, r *kgo.Record) {
	msg := kafkax.FromRecord(r)
	if msg.Type != TypeSeatsChanged {
		f.metrics.Record("ignored") // a newer producer may add types: skip what we do not know
		return
	}
	eventID, payload, err := Encode(msg.Payload)
	if err != nil {
		f.metrics.Record("invalid")
		f.logger.WarnContext(ctx, "invalid seat event", slog.String("message_id", msg.ID), slog.Any("error", err))
		return
	}
	f.pub.Publish(eventID, payload)
	f.metrics.Record("published")
	f.metrics.Delay(f.now().Sub(r.Timestamp))
}

// Encode turns a SeatsChanged payload (protojson) into the client message and returns the event ID
// it belongs to.
func Encode(payload []byte) (eventID string, msg []byte, err error) {
	var m bookingv1.SeatsChanged
	if err := protojson.Unmarshal(payload, &m); err != nil {
		return "", nil, fmt.Errorf("decode SeatsChanged: %w", err)
	}
	id, err := uuid.Parse(m.GetEventId())
	if err != nil {
		return "", nil, fmt.Errorf("event_id: %w", err)
	}
	u := Update{Type: "seats_changed", EventID: id.String(), Seats: make([]SeatState, 0, len(m.GetSeats()))}
	for _, s := range m.GetSeats() {
		u.Seats = append(u.Seats, SeatState{SeatID: s.GetSeatId(), Status: s.GetStatus(), Version: s.GetVersion()})
	}
	out, err := json.Marshal(u)
	if err != nil {
		return "", nil, fmt.Errorf("encode update: %w", err)
	}
	return u.EventID, out, nil
}
