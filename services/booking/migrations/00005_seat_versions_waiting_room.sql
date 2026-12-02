-- +goose Up
-- Realtime seat map (ADR-0013): every status change of a seat increments its version, and the
-- change is published (seat events). Clients apply an update only if its version is newer than
-- what they have, so a REST snapshot and the live stream can be merged safely. The counter is per
-- seat row — the row is being updated anyway, so it adds no contention (unlike a per-event counter).
ALTER TABLE seats
    ADD COLUMN version bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT seats_version_check CHECK (version >= 0);

-- Flash sales (ADR-0014): buyers of an event with a waiting room must queue and get an admission
-- token before they can place an order.
ALTER TABLE events
    ADD COLUMN waiting_room boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE events DROP COLUMN waiting_room;
ALTER TABLE seats
    DROP CONSTRAINT seats_version_check,
    DROP COLUMN version;
