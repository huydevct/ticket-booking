-- +goose Up
CREATE TABLE venues (
    id         uuid        PRIMARY KEY,
    name       text        NOT NULL,
    address    text        NOT NULL,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL
);

CREATE TABLE events (
    id           uuid        PRIMARY KEY,
    venue_id     uuid        NOT NULL REFERENCES venues (id),
    name         text        NOT NULL,
    description  text        NOT NULL DEFAULT '',
    starts_at    timestamptz NOT NULL,
    ends_at      timestamptz NOT NULL,
    currency     text        NOT NULL,
    status       text        NOT NULL,
    published_at timestamptz,
    created_at   timestamptz NOT NULL,
    updated_at   timestamptz NOT NULL,
    CONSTRAINT events_time_range CHECK (ends_at > starts_at),
    CONSTRAINT events_currency_check CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT events_status_check CHECK (status IN ('draft', 'published', 'cancelled'))
);

CREATE INDEX events_venue_id_idx ON events (venue_id);
-- Supports keyset pagination: WHERE status = ? AND (starts_at, id) > (?, ?) ORDER BY starts_at, id
CREATE INDEX events_status_starts_at_id_idx ON events (status, starts_at, id);

CREATE TABLE seats (
    id           uuid        PRIMARY KEY,
    event_id     uuid        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    section      text        NOT NULL,
    row_label    text        NOT NULL,
    number       integer     NOT NULL,
    price_amount bigint      NOT NULL,
    status       text        NOT NULL DEFAULT 'available',
    created_at   timestamptz NOT NULL,
    -- The unique index also serves lookups by event_id (leading column), so no separate index is needed.
    CONSTRAINT seats_event_position_key UNIQUE (event_id, section, row_label, number),
    CONSTRAINT seats_number_check CHECK (number > 0),
    CONSTRAINT seats_price_check CHECK (price_amount >= 0),
    CONSTRAINT seats_status_check CHECK (status IN ('available', 'held', 'sold'))
);

-- +goose Down
DROP TABLE seats;
DROP TABLE events;
DROP TABLE venues;
