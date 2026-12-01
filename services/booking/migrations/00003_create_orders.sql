-- +goose Up
CREATE TABLE orders (
    id              uuid        PRIMARY KEY,
    user_id         uuid        NOT NULL REFERENCES users (id),
    event_id        uuid        NOT NULL REFERENCES events (id),
    status          text        NOT NULL,
    total_amount    bigint      NOT NULL DEFAULT 0,
    currency        text        NOT NULL,
    expires_at      timestamptz NOT NULL,
    -- Idempotency: the key is stored in the same transaction as the hold, so a retried
    -- request can never create a second order. request_hash detects key reuse with a different body.
    idempotency_key text        NOT NULL,
    request_hash    bytea       NOT NULL,
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,
    CONSTRAINT orders_user_idempotency_key UNIQUE (user_id, idempotency_key),
    CONSTRAINT orders_status_check CHECK (status IN ('pending', 'confirmed', 'cancelled', 'expired')),
    CONSTRAINT orders_total_check CHECK (total_amount >= 0)
);

-- The expiry worker scans only pending orders, oldest expiry first.
CREATE INDEX orders_pending_expires_at_idx ON orders (expires_at) WHERE status = 'pending';
CREATE INDEX orders_user_id_idx ON orders (user_id);

CREATE TABLE order_items (
    order_id     uuid   NOT NULL REFERENCES orders (id) ON DELETE CASCADE,
    seat_id      uuid   NOT NULL REFERENCES seats (id),
    price_amount bigint NOT NULL,
    PRIMARY KEY (order_id, seat_id),
    CONSTRAINT order_items_price_check CHECK (price_amount >= 0)
);

CREATE INDEX order_items_seat_id_idx ON order_items (seat_id);

-- A seat points at the single order that holds or bought it. Because it is one column on one row,
-- two orders can never own the same seat at the same time.
ALTER TABLE seats
    ADD COLUMN order_id    uuid REFERENCES orders (id),
    ADD COLUMN held_until  timestamptz,
    -- Highest fencing token that has written this row (used by the redis lock strategy).
    ADD COLUMN fence_token bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT seats_owner_consistency CHECK ((status = 'available') = (order_id IS NULL)),
    ADD CONSTRAINT seats_hold_consistency CHECK ((status = 'held') = (held_until IS NOT NULL));

CREATE INDEX seats_order_id_idx ON seats (order_id) WHERE order_id IS NOT NULL;

-- +goose Down
DROP INDEX seats_order_id_idx;
ALTER TABLE seats
    DROP CONSTRAINT seats_hold_consistency,
    DROP CONSTRAINT seats_owner_consistency,
    DROP COLUMN fence_token,
    DROP COLUMN held_until,
    DROP COLUMN order_id;
DROP TABLE order_items;
DROP TABLE orders;
