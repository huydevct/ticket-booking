-- name: CreateOrder :exec
INSERT INTO orders (id, user_id, event_id, status, total_amount, currency, expires_at,
                    idempotency_key, request_hash, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11);

-- name: GetOrder :one
SELECT * FROM orders WHERE id = $1;

-- name: GetOrderForUpdate :one
SELECT * FROM orders WHERE id = $1 FOR UPDATE;

-- name: GetOrderByIdempotencyKey :one
SELECT * FROM orders WHERE user_id = $1 AND idempotency_key = $2;

-- name: UpdateOrder :exec
UPDATE orders
SET status = @status, total_amount = @total_amount, failure_reason = @failure_reason,
    expires_at = @expires_at, updated_at = @updated_at
WHERE id = @id;

-- name: ListDueOrdersForUpdate :many
-- SKIP LOCKED: several worker replicas each take a different batch instead of waiting on each other.
SELECT * FROM orders
WHERE status = 'pending' AND expires_at <= @now
ORDER BY expires_at
LIMIT @lim
FOR UPDATE SKIP LOCKED;

-- name: CreateOrderItems :copyfrom
INSERT INTO order_items (order_id, seat_id, price_amount) VALUES ($1, $2, $3);

-- name: ListOrderItems :many
SELECT * FROM order_items WHERE order_id = $1 ORDER BY seat_id;

-- ---------------------------------------------------------------------------
-- Seat holds. Three strategies, see ADR-0005.
-- A seat is holdable when it is available, or held by a hold that has expired.
-- ---------------------------------------------------------------------------

-- name: HoldSeatsConditional :many
-- Strategy "conditional": one atomic UPDATE. Under READ COMMITTED, a concurrent writer makes this
-- statement wait for the row lock and then re-check the WHERE clause on the new row version,
-- so only one transaction can win a seat.
-- Every status change increments version (seat events, ADR-0013).
UPDATE seats
SET status = 'held', order_id = @order_id, held_until = @held_until, version = version + 1
WHERE event_id = @event_id
  AND id = ANY (@seat_ids::uuid[])
  AND (status = 'available' OR (status = 'held' AND held_until <= @now))
RETURNING *;

-- name: LockSeatsForUpdate :many
-- Strategy "pessimistic": lock the rows (in id order to avoid deadlocks), decide in Go, then update.
SELECT * FROM seats
WHERE event_id = @event_id AND id = ANY (@seat_ids::uuid[])
ORDER BY id
FOR UPDATE;

-- name: GetSeatsByIDs :many
SELECT * FROM seats
WHERE event_id = @event_id AND id = ANY (@seat_ids::uuid[])
ORDER BY id;

-- name: MarkSeatsHeld :many
-- Used after the caller has verified the seats (pessimistic) or holds a distributed lock (redis).
-- With a fencing token (@fence > 0), rows already written by a newer token are skipped: a client
-- whose lock expired and was taken over by someone else cannot overwrite the newer hold.
UPDATE seats
SET status = 'held', order_id = @order_id, held_until = @held_until,
    fence_token = GREATEST(fence_token, @fence::bigint), version = version + 1
WHERE id = ANY (@seat_ids::uuid[])
  AND (@fence::bigint = 0 OR fence_token < @fence::bigint)
RETURNING id, event_id, status, version;

-- name: SellOrderSeats :many
UPDATE seats
SET status = 'sold', held_until = NULL, version = version + 1
WHERE order_id = @order_id AND status = 'held'
RETURNING id, event_id, status, version;

-- name: ReleaseOrderSeats :many
UPDATE seats
SET status = 'available', order_id = NULL, held_until = NULL, version = version + 1
WHERE order_id = @order_id AND status = 'held'
RETURNING id, event_id, status, version;

-- name: ExtendOrderHold :execrows
-- The payment saga keeps the seats held while it runs (lazy reclaim respects held_until).
UPDATE seats
SET held_until = @held_until
WHERE order_id = @order_id AND status = 'held';
