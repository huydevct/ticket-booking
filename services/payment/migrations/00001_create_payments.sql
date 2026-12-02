-- +goose Up
-- One payment per order: order_id is the idempotency key of Charge.
CREATE TABLE payments (
    id             uuid        PRIMARY KEY,           -- also the idempotency key sent to the bank
    order_id       uuid        NOT NULL,
    customer_id    uuid        NOT NULL,
    amount         bigint      NOT NULL,               -- minor units
    currency       text        NOT NULL,
    status         text        NOT NULL,
    failure_reason text,
    bank_charge_id text,
    attempts       integer     NOT NULL DEFAULT 0,     -- how many times we called the bank
    created_at     timestamptz NOT NULL,
    updated_at     timestamptz NOT NULL,

    CONSTRAINT payments_order_id_key UNIQUE (order_id),
    CONSTRAINT payments_amount_check CHECK (amount > 0 AND amount <= 1000000000000000),
    CONSTRAINT payments_currency_check CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT payments_status_check CHECK (status IN ('pending', 'succeeded', 'failed', 'refunded')),
    CONSTRAINT payments_failure_reason_check CHECK ((status = 'failed') = (failure_reason IS NOT NULL)),
    CONSTRAINT payments_bank_charge_check CHECK (status NOT IN ('succeeded', 'refunded') OR bank_charge_id IS NOT NULL)
);

-- Reconciliation looks for payments stuck in pending.
CREATE INDEX payments_pending_updated_at_idx ON payments (updated_at) WHERE status = 'pending';
CREATE INDEX payments_created_at_idx ON payments (created_at);

-- +goose Down
DROP TABLE payments;
