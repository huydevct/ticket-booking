-- +goose Up
-- Transactional outbox (pkg/outbox): payment events (PaymentSucceeded/Failed/Refunded) are written
-- here in the same transaction as the payment's status change, and a relay publishes them to Kafka.
-- Payment needs no inbox: its commands are deduplicated by order_id (one payment per order).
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

-- +goose Down
DROP TABLE outbox_messages;
