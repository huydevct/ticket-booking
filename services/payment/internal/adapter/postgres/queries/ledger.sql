-- name: GetLedgerAccountID :one
SELECT id FROM ledger_accounts WHERE code = @code AND currency = @currency;

-- name: InsertLedgerAccountIfAbsent :exec
-- DO NOTHING (not a no-op DO UPDATE) so posting never row-locks a hot account like bank_clearing.
INSERT INTO ledger_accounts (id, code, currency, type, created_at)
VALUES (@id, @code, @currency, @type, @created_at)
ON CONFLICT (code, currency) DO NOTHING;

-- name: InsertLedgerTransaction :exec
INSERT INTO ledger_transactions (id, kind, payment_id, currency, created_at)
VALUES (@id, @kind, @payment_id, @currency, @created_at);

-- name: InsertLedgerEntries :copyfrom
INSERT INTO ledger_entries (transaction_id, account_id, currency, amount)
VALUES (@transaction_id, @account_id, @currency, @amount);

-- name: ListAccountBalances :many
SELECT * FROM ledger_account_balances ORDER BY currency, code;

-- name: CountUnbalancedTransactions :one
-- Should always be 0: the deferred trigger rejects unbalanced transactions at commit.
SELECT count(*) FROM (
    SELECT t.id
    FROM ledger_transactions t
    LEFT JOIN ledger_entries e ON e.transaction_id = t.id
    GROUP BY t.id
    HAVING count(e.id) < 2 OR coalesce(sum(e.amount), 0) <> 0
) unbalanced;

-- name: ListPaymentLedgerEntries :many
SELECT t.kind, a.code AS account_code, e.currency, e.amount
FROM ledger_transactions t
JOIN ledger_entries e ON e.transaction_id = t.id
JOIN ledger_accounts a ON a.id = e.account_id
WHERE t.payment_id = @payment_id
ORDER BY e.id;
