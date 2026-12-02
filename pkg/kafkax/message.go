// Package kafkax holds the Kafka plumbing shared by the services (franz-go): a message envelope in
// CloudEvents binary mode, topic creation, and an at-least-once consumer with a retry topic and a
// dead-letter queue.
package kafkax

import (
	"strconv"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// Headers. The envelope follows the CloudEvents Kafka protocol binding (binary mode): metadata in
// headers, the payload as the record value — so the value stays a plain JSON document that any
// tool (Redpanda Console, rpk) can read.
const (
	HeaderID          = "ce_id"
	HeaderType        = "ce_type"
	HeaderSource      = "ce_source"
	HeaderSpecVersion = "ce_specversion"
	HeaderTime        = "ce_time"
	HeaderContentType = "content-type"

	// HeaderRequestID carries the request ID of the HTTP request that caused the message.
	HeaderRequestID = "x-request-id"

	// Retry / dead-letter bookkeeping, added by the consumer when it forwards a record.
	HeaderAttempt           = "x-retry-attempt"    // attempt number of the next delivery (2, 3, ...)
	HeaderNotBefore         = "x-retry-not-before" // RFC 3339; the retry consumer waits until then
	HeaderOriginalTopic     = "x-original-topic"   // where the message was first consumed from
	HeaderOriginalPartition = "x-original-partition"
	HeaderOriginalOffset    = "x-original-offset"
	HeaderError             = "x-error" // last handler error
)

// ContentTypeJSON is the content type of every payload we produce.
const ContentTypeJSON = "application/json"

// Message is one event or command.
type Message struct {
	ID          string    // unique per message: consumers deduplicate on it
	Type        string    // e.g. payment.v1.PaymentSucceeded
	Source      string    // producing service
	Time        time.Time // when it happened (not when it was published)
	Topic       string
	Key         string // partition key: messages with the same key keep their order
	ContentType string
	Payload     []byte
	// Headers are every other header: trace context, request ID, retry bookkeeping.
	Headers map[string]string

	// Set on consumed messages.
	Partition int32
	Offset    int64
}

// Attempt returns the delivery attempt of a consumed message (1 for the first delivery).
func (m Message) Attempt() int {
	n, err := strconv.Atoi(m.Headers[HeaderAttempt])
	if err != nil || n < 1 {
		return 1
	}
	return n
}

// NotBefore returns when a retried message may be processed again (zero = now).
func (m Message) NotBefore() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, m.Headers[HeaderNotBefore])
	return t
}

// Record converts the message into a Kafka record.
func (m Message) Record() *kgo.Record {
	hs := make([]kgo.RecordHeader, 0, len(m.Headers)+6)
	add := func(k, v string) {
		if v != "" {
			hs = append(hs, kgo.RecordHeader{Key: k, Value: []byte(v)})
		}
	}
	add(HeaderID, m.ID)
	add(HeaderType, m.Type)
	add(HeaderSource, m.Source)
	add(HeaderSpecVersion, "1.0")
	if !m.Time.IsZero() {
		add(HeaderTime, m.Time.UTC().Format(time.RFC3339Nano))
	}
	add(HeaderContentType, m.ContentType)
	for k, v := range m.Headers {
		switch k {
		case HeaderID, HeaderType, HeaderSource, HeaderSpecVersion, HeaderTime, HeaderContentType:
			continue // the envelope fields above win
		}
		add(k, v)
	}
	return &kgo.Record{Topic: m.Topic, Key: []byte(m.Key), Value: m.Payload, Headers: hs}
}

// FromRecord converts a consumed Kafka record into a message.
func FromRecord(r *kgo.Record) Message {
	m := Message{
		Topic: r.Topic, Key: string(r.Key), Payload: r.Value, Partition: r.Partition, Offset: r.Offset,
		Headers: make(map[string]string, len(r.Headers)),
	}
	for _, h := range r.Headers {
		v := string(h.Value)
		switch h.Key {
		case HeaderID:
			m.ID = v
		case HeaderType:
			m.Type = v
		case HeaderSource:
			m.Source = v
		case HeaderTime:
			m.Time, _ = time.Parse(time.RFC3339Nano, v)
		case HeaderContentType:
			m.ContentType = v
		case HeaderSpecVersion:
		default:
			m.Headers[h.Key] = v
		}
	}
	return m
}
