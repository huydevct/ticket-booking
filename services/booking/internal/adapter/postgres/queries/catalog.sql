-- name: CreateVenue :exec
INSERT INTO venues (id, name, address, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5);

-- name: GetVenue :one
SELECT * FROM venues WHERE id = $1;

-- name: ListVenues :many
-- Keyset pagination on id (UUIDv7 => creation order).
SELECT * FROM venues
WHERE sqlc.narg('after_id')::uuid IS NULL OR id > sqlc.narg('after_id')::uuid
ORDER BY id
LIMIT sqlc.arg('lim');

-- name: CreateEvent :exec
INSERT INTO events (id, venue_id, name, description, starts_at, ends_at, currency, status,
                    published_at, waiting_room, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12);

-- name: GetEvent :one
SELECT * FROM events WHERE id = $1;

-- name: GetEventForUpdate :one
SELECT * FROM events WHERE id = $1 FOR UPDATE;

-- name: UpdateEvent :exec
UPDATE events
SET name         = @name,
    description  = @description,
    starts_at    = @starts_at,
    ends_at      = @ends_at,
    status       = @status,
    published_at = @published_at,
    waiting_room = @waiting_room,
    updated_at   = @updated_at
WHERE id = @id;

-- name: ListEvents :many
-- Keyset pagination on (starts_at, id): stable ordering even when events share a start time.
SELECT * FROM events
WHERE status = ANY (sqlc.arg('statuses')::text[])
  AND (sqlc.narg('after_starts_at')::timestamptz IS NULL
       OR (starts_at, id) > (sqlc.narg('after_starts_at')::timestamptz, sqlc.narg('after_id')::uuid))
ORDER BY starts_at, id
LIMIT sqlc.arg('lim');

-- name: CreateSeats :copyfrom
INSERT INTO seats (id, event_id, section, row_label, number, price_amount, status, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: ListSeatsByEvent :many
SELECT * FROM seats
WHERE event_id = $1
ORDER BY section, row_label, number;

-- name: CountSeatsByEvent :one
SELECT count(*) FROM seats WHERE event_id = $1;
