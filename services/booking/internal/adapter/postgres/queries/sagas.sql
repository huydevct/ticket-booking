-- name: CreateSaga :exec
INSERT INTO order_sagas (order_id, state, attempts, deadline_at, payment_id, failure_reason, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: GetSaga :one
SELECT * FROM order_sagas WHERE order_id = $1;

-- name: GetSagaForUpdate :one
SELECT * FROM order_sagas WHERE order_id = $1 FOR UPDATE;

-- name: UpdateSaga :exec
UPDATE order_sagas
SET state = @state, attempts = @attempts, deadline_at = @deadline_at, payment_id = @payment_id,
    failure_reason = @failure_reason, updated_at = @updated_at
WHERE order_id = @order_id;

-- name: ListDueSagas :many
-- No locks here: the caller locks each order (order row first, then saga row — the same order as
-- every other code path, so no deadlock) and re-checks that the step is still due.
SELECT order_id FROM order_sagas
WHERE state IN ('awaiting_payment', 'compensating') AND deadline_at <= @now
ORDER BY deadline_at
LIMIT @lim;
