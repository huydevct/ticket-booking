// Package outbox implements the transactional outbox and the inbox on PostgreSQL.
//
// Outbox: a service never publishes to Kafka directly. It inserts the message into outbox_messages
// in the SAME database transaction as the state change it describes, and a relay publishes the
// rows afterwards. Either both the state change and the message exist, or neither — no dual write.
//
// Inbox: a consumer records each message ID it has handled in inbox_messages, in the same
// transaction as the handling, so a re-delivered message is recognised and skipped.
//
// Each service owns these tables in its own database; the schema is in SchemaSQL.
//
// Enqueue also sends a NOTIFY on NotifyChannel. PostgreSQL delivers it only when the transaction
// commits (never for a rollback), and the relay LISTENs for it: a message is published right after
// its transaction commits instead of at the next poll (ADR-0016).
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/tracing"
)

// NotifyChannel is the LISTEN/NOTIFY channel that wakes the relay up.
const NotifyChannel = "outbox_messages"

// SchemaSQL creates the outbox and inbox tables. Services copy it into a goose migration
// (migrations are per service); tests use it directly.
const SchemaSQL = `
CREATE TABLE outbox_messages (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY, -- publish order
    message_id   uuid        NOT NULL UNIQUE,
    topic        text        NOT NULL,
    key          text        NOT NULL,
    type         text        NOT NULL,
    payload      bytea       NOT NULL,
    headers      jsonb       NOT NULL DEFAULT '{}',
    created_at   timestamptz NOT NULL,
    published_at timestamptz
);
CREATE INDEX outbox_messages_unpublished_idx ON outbox_messages (id) WHERE published_at IS NULL;
CREATE INDEX outbox_messages_published_at_idx ON outbox_messages (published_at) WHERE published_at IS NOT NULL;

CREATE TABLE inbox_messages (
    consumer     text        NOT NULL,
    message_id   text        NOT NULL,
    processed_at timestamptz NOT NULL,
    PRIMARY KEY (consumer, message_id)
);
CREATE INDEX inbox_messages_processed_at_idx ON inbox_messages (processed_at);
`

// DBTX is a pgx connection, pool or transaction. Pass the transaction of the state change.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Message is a message to publish.
type Message struct {
	Topic   string
	Key     string // partition key; messages with the same key are published in insertion order
	Type    string
	Payload []byte // JSON
}

// Writer inserts messages into the outbox.
type Writer struct {
	Source string           // producing service, e.g. "booking"
	Now    func() time.Time // defaults to time.Now
}

// Enqueue inserts the messages into the outbox using db, which must be the transaction of the
// state change. The trace context and request ID of ctx are stored with each message so the
// consumer continues the same trace.
func (w Writer) Enqueue(ctx context.Context, db DBTX, msgs ...Message) error {
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	headers := map[string]string{kafkax.HeaderSource: w.Source, kafkax.HeaderContentType: kafkax.ContentTypeJSON}
	tracing.Inject(ctx, headers)
	if id := logx.RequestID(ctx); id != "" {
		headers[kafkax.HeaderRequestID] = id
	}
	hs, err := json.Marshal(headers)
	if err != nil {
		return fmt.Errorf("outbox headers: %w", err)
	}
	for _, m := range msgs {
		if m.Topic == "" || m.Key == "" || m.Type == "" {
			return fmt.Errorf("outbox: topic, key and type are required (got %q %q %q)", m.Topic, m.Key, m.Type)
		}
		_, err := db.Exec(ctx,
			`-- name: OutboxEnqueue :exec
			INSERT INTO outbox_messages (message_id, topic, key, type, payload, headers, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			uuid.Must(uuid.NewV7()), m.Topic, m.Key, m.Type, m.Payload, hs, now().UTC())
		if err != nil {
			return fmt.Errorf("insert outbox message %s: %w", m.Type, err)
		}
	}
	// Delivered at commit; several notifications of one transaction are folded into one.
	if _, err := db.Exec(ctx, "-- name: OutboxNotify :exec\nSELECT pg_notify($1, '')", NotifyChannel); err != nil {
		return fmt.Errorf("notify relay: %w", err)
	}
	return nil
}

// Claim records that consumer handled messageID, using db (the transaction of the handling).
// It returns false if the message was already handled: the caller must then skip it.
//
// The row is inserted before the handling on purpose: a concurrent delivery of the same message
// waits on the primary key until the first transaction ends, then sees it as a duplicate.
func Claim(ctx context.Context, db DBTX, consumer, messageID string, now time.Time) (bool, error) {
	if messageID == "" {
		return false, fmt.Errorf("inbox: message without an ID")
	}
	tag, err := db.Exec(ctx,
		`-- name: InboxClaim :exec
		INSERT INTO inbox_messages (consumer, message_id, processed_at) VALUES ($1, $2, $3)
		 ON CONFLICT DO NOTHING`, consumer, messageID, now.UTC())
	if err != nil {
		return false, fmt.Errorf("inbox claim: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
