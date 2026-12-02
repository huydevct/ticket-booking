-- name: InsertPaymentIfAbsent :one
-- Returns no row when the order already has a payment (ON CONFLICT DO NOTHING).
INSERT INTO payments (id, order_id, customer_id, amount, currency, status, failure_reason, bank_charge_id, attempts, created_at, updated_at)
VALUES (@id, @order_id, @customer_id, @amount, @currency, @status, @failure_reason, @bank_charge_id, @attempts, @created_at, @updated_at)
ON CONFLICT (order_id) DO NOTHING
RETURNING *;

-- name: GetPayment :one
SELECT * FROM payments WHERE id = @id;

-- name: GetPaymentForUpdate :one
SELECT * FROM payments WHERE id = @id FOR UPDATE;

-- name: GetPaymentByOrderID :one
SELECT * FROM payments WHERE order_id = @order_id;

-- name: StartPaymentAttempt :one
-- Records a call to the bank. Only pending payments can be attempted; no row = not pending anymore.
UPDATE payments
SET attempts = attempts + 1, updated_at = @now
WHERE id = @id AND status = 'pending'
RETURNING *;

-- name: UpdatePayment :exec
UPDATE payments
SET status = @status, failure_reason = @failure_reason, bank_charge_id = @bank_charge_id, updated_at = @updated_at
WHERE id = @id;

-- name: AbandonPayment :execrows
-- Gives up on a payment the bank never saw. The updated_at condition loses against a concurrent
-- attempt, which bumps updated_at first.
UPDATE payments
SET status = 'failed', failure_reason = 'abandoned', updated_at = @now
WHERE id = @id AND status = 'pending' AND updated_at <= @cutoff;

-- name: ListStalePendingPayments :many
SELECT * FROM payments
WHERE status = 'pending' AND updated_at <= @cutoff
ORDER BY updated_at
LIMIT @lim;

-- name: ListSettledPaymentsSince :many
SELECT * FROM payments
WHERE status IN ('succeeded', 'refunded') AND created_at >= @since
ORDER BY created_at;

-- name: ExpectedClearingBalances :many
-- What the bank_clearing account should hold according to the payments table.
SELECT currency, sum(amount)::bigint AS amount
FROM payments
WHERE status = 'succeeded'
GROUP BY currency
ORDER BY currency;
