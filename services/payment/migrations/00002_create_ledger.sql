-- +goose Up
-- Double-entry ledger. Rules, enforced by the database and not only by the code:
--   * every transaction has >= 2 entries whose amounts sum to 0 (debit > 0, credit < 0);
--   * entries use the currency of their transaction and of their account;
--   * the ledger is append-only: corrections are new (reversing) transactions;
--   * balances are never stored — they are SUM(entries), see ledger_account_balances.

CREATE TABLE ledger_accounts (
    id         uuid        PRIMARY KEY,
    code       text        NOT NULL,   -- e.g. bank_clearing, ticket_sales
    currency   text        NOT NULL,
    type       text        NOT NULL,
    created_at timestamptz NOT NULL,

    CONSTRAINT ledger_accounts_code_currency_key UNIQUE (code, currency),
    CONSTRAINT ledger_accounts_id_currency_key UNIQUE (id, currency), -- target of the entries FK
    CONSTRAINT ledger_accounts_currency_check CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT ledger_accounts_type_check CHECK (type IN ('asset', 'liability', 'equity', 'revenue', 'expense'))
);

CREATE TABLE ledger_transactions (
    id          uuid        PRIMARY KEY,
    kind        text        NOT NULL,
    payment_id  uuid        NOT NULL REFERENCES payments (id),
    currency    text        NOT NULL,
    created_at  timestamptz NOT NULL,

    -- a payment is booked as charged at most once and refunded at most once
    CONSTRAINT ledger_transactions_payment_id_kind_key UNIQUE (payment_id, kind),
    CONSTRAINT ledger_transactions_id_currency_key UNIQUE (id, currency),
    CONSTRAINT ledger_transactions_kind_check CHECK (kind IN ('charge', 'refund'))
);

CREATE TABLE ledger_entries (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    transaction_id uuid   NOT NULL,
    account_id     uuid   NOT NULL,
    currency       text   NOT NULL,
    amount         bigint NOT NULL,  -- debit > 0, credit < 0

    CONSTRAINT ledger_entries_amount_check CHECK (amount <> 0),
    -- composite FKs: an entry cannot mix currencies with its transaction or its account
    CONSTRAINT ledger_entries_transaction_fkey FOREIGN KEY (transaction_id, currency)
        REFERENCES ledger_transactions (id, currency),
    CONSTRAINT ledger_entries_account_fkey FOREIGN KEY (account_id, currency)
        REFERENCES ledger_accounts (id, currency)
);

CREATE INDEX ledger_entries_transaction_id_idx ON ledger_entries (transaction_id);
CREATE INDEX ledger_entries_account_id_idx ON ledger_entries (account_id);

-- Balance check, run at COMMIT (deferred) so all entries of the transaction are visible.
-- +goose StatementBegin
CREATE FUNCTION ledger_check_balanced() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    tx_id uuid;
    n     bigint;
    total numeric;
BEGIN
    IF TG_TABLE_NAME = 'ledger_entries' THEN
        tx_id := NEW.transaction_id;
    ELSE
        tx_id := NEW.id;
    END IF;
    SELECT count(*), coalesce(sum(amount), 0) INTO n, total FROM ledger_entries WHERE transaction_id = tx_id;
    IF n < 2 OR total <> 0 THEN
        RAISE EXCEPTION 'ledger transaction % is unbalanced: % entries, sum %', tx_id, n, total
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_transaction_balanced';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER ledger_transactions_balanced
    AFTER INSERT ON ledger_transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_balanced();

CREATE CONSTRAINT TRIGGER ledger_entries_balanced
    AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger_check_balanced();

-- Append-only: history is never rewritten.
-- +goose StatementBegin
CREATE FUNCTION ledger_reject_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'the ledger is append-only (% on %)', TG_OP, TG_TABLE_NAME
        USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ledger_transactions_append_only
    BEFORE UPDATE OR DELETE ON ledger_transactions
    FOR EACH ROW EXECUTE FUNCTION ledger_reject_change();

CREATE TRIGGER ledger_entries_append_only
    BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_reject_change();

-- Balances are always derived from the entries.
CREATE VIEW ledger_account_balances AS
SELECT a.id, a.code, a.currency, a.type,
       coalesce(sum(e.amount), 0)::bigint AS balance,
       count(e.id)                        AS entry_count
FROM ledger_accounts a
LEFT JOIN ledger_entries e ON e.account_id = a.id
GROUP BY a.id;

-- +goose Down
DROP VIEW ledger_account_balances;
DROP TABLE ledger_entries;
DROP TABLE ledger_transactions;
DROP TABLE ledger_accounts;
DROP FUNCTION ledger_reject_change();
DROP FUNCTION ledger_check_balanced();
