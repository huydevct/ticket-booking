-- +goose Up
-- Confirming an order is now a saga (ADR-0011): the order waits in "confirming" while payment runs
-- asynchronously, and ends "confirmed" or "failed".
ALTER TABLE orders
    DROP CONSTRAINT orders_status_check,
    ADD CONSTRAINT orders_status_check
        CHECK (status IN ('pending', 'confirming', 'confirmed', 'cancelled', 'expired', 'failed')),
    ADD COLUMN failure_reason text,
    ADD CONSTRAINT orders_failure_reason_check CHECK ((status = 'failed') = (failure_reason IS NOT NULL));

-- One saga per order: the state of "pay, then confirm — or release and refund".
CREATE TABLE order_sagas (
    order_id       uuid        PRIMARY KEY REFERENCES orders (id),
    state          text        NOT NULL,
    -- How many times the command of the current step was sent (the step is retried on timeout).
    attempts       integer     NOT NULL DEFAULT 1,
    -- When the current step times out (awaiting_payment / compensating only).
    deadline_at    timestamptz NOT NULL,
    payment_id     text,
    failure_reason text,
    created_at     timestamptz NOT NULL,
    updated_at     timestamptz NOT NULL,
    CONSTRAINT order_sagas_state_check
        CHECK (state IN ('awaiting_payment', 'completed', 'aborted', 'compensating', 'compensated')),
    CONSTRAINT order_sagas_attempts_check CHECK (attempts >= 1)
);

-- The timeout checker scans only sagas that are still running, earliest deadline first.
CREATE INDEX order_sagas_active_deadline_idx ON order_sagas (deadline_at)
    WHERE state IN ('awaiting_payment', 'compensating');

-- Transactional outbox and inbox (pkg/outbox.SchemaSQL, ADR-0010).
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

-- +goose Down
DROP TABLE inbox_messages;
DROP TABLE outbox_messages;
DROP TABLE order_sagas;
-- Fails if orders in the new states exist: resolve them first (there is no lossless way back).
ALTER TABLE orders
    DROP CONSTRAINT orders_failure_reason_check,
    DROP COLUMN failure_reason,
    DROP CONSTRAINT orders_status_check,
    ADD CONSTRAINT orders_status_check CHECK (status IN ('pending', 'confirmed', 'cancelled', 'expired'));
