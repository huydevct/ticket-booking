package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/postgres/sqlcgen"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
)

type paymentRepo struct{ q *sqlcgen.Queries }

func toPayment(r sqlcgen.Payment) domain.Payment {
	p := domain.Payment{
		ID: r.ID, OrderID: r.OrderID, CustomerID: r.CustomerID,
		Amount: domain.Money{Amount: r.Amount, Currency: r.Currency},
		Status: domain.PaymentStatus(r.Status), Attempts: int(r.Attempts),
		CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
	if r.FailureReason != nil {
		p.FailureReason = *r.FailureReason
	}
	if r.BankChargeID != nil {
		p.BankChargeID = *r.BankChargeID
	}
	return p
}

func toPayments(rows []sqlcgen.Payment) []domain.Payment {
	out := make([]domain.Payment, len(rows))
	for i, r := range rows {
		out[i] = toPayment(r)
	}
	return out
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (r paymentRepo) GetOrCreate(ctx context.Context, p domain.Payment) (domain.Payment, bool, error) {
	row, err := r.q.InsertPaymentIfAbsent(ctx, sqlcgen.InsertPaymentIfAbsentParams{
		ID: p.ID, OrderID: p.OrderID, CustomerID: p.CustomerID, Amount: p.Amount.Amount, Currency: p.Amount.Currency,
		Status: string(p.Status), FailureReason: nullable(p.FailureReason), BankChargeID: nullable(p.BankChargeID),
		Attempts:  int32(p.Attempts), //nolint:gosec // attempts is a small counter
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	})
	if err == nil {
		return toPayment(row), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.Payment{}, false, mapErr(err, "payment")
	}
	existing, err := r.GetByOrderID(ctx, p.OrderID)
	return existing, false, err
}

func (r paymentRepo) Get(ctx context.Context, id uuid.UUID) (domain.Payment, error) {
	row, err := r.q.GetPayment(ctx, id)
	return toPayment(row), mapErr(err, "payment")
}

func (r paymentRepo) GetForUpdate(ctx context.Context, id uuid.UUID) (domain.Payment, error) {
	row, err := r.q.GetPaymentForUpdate(ctx, id)
	return toPayment(row), mapErr(err, "payment")
}

func (r paymentRepo) GetByOrderID(ctx context.Context, orderID uuid.UUID) (domain.Payment, error) {
	row, err := r.q.GetPaymentByOrderID(ctx, orderID)
	return toPayment(row), mapErr(err, "payment")
}

func (r paymentRepo) StartAttempt(ctx context.Context, id uuid.UUID, now time.Time) (domain.Payment, error) {
	row, err := r.q.StartPaymentAttempt(ctx, sqlcgen.StartPaymentAttemptParams{ID: id, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Payment{}, app.ErrNotPending
	}
	return toPayment(row), mapErr(err, "payment")
}

func (r paymentRepo) Update(ctx context.Context, p domain.Payment) error {
	return mapErr(r.q.UpdatePayment(ctx, sqlcgen.UpdatePaymentParams{
		ID: p.ID, Status: string(p.Status), FailureReason: nullable(p.FailureReason),
		BankChargeID: nullable(p.BankChargeID), UpdatedAt: p.UpdatedAt,
	}), "payment")
}

func (r paymentRepo) Abandon(ctx context.Context, id uuid.UUID, cutoff, now time.Time) (bool, error) {
	n, err := r.q.AbandonPayment(ctx, sqlcgen.AbandonPaymentParams{ID: id, Cutoff: cutoff, Now: now})
	return n == 1, mapErr(err, "payment")
}

func (r paymentRepo) ListStalePending(ctx context.Context, cutoff time.Time, limit int) ([]domain.Payment, error) {
	rows, err := r.q.ListStalePendingPayments(ctx, sqlcgen.ListStalePendingPaymentsParams{
		Cutoff: cutoff, Lim: int32(limit), //nolint:gosec // limit is validated by the config
	})
	return toPayments(rows), mapErr(err, "payments")
}

func (r paymentRepo) ListSettledSince(ctx context.Context, since time.Time) ([]domain.Payment, error) {
	rows, err := r.q.ListSettledPaymentsSince(ctx, since)
	return toPayments(rows), mapErr(err, "payments")
}

func (r paymentRepo) ExpectedClearing(ctx context.Context) (map[string]int64, error) {
	rows, err := r.q.ExpectedClearingBalances(ctx)
	if err != nil {
		return nil, mapErr(err, "payments")
	}
	out := make(map[string]int64, len(rows))
	for _, row := range rows {
		out[row.Currency] = row.Amount
	}
	return out, nil
}

type ledgerRepo struct{ q *sqlcgen.Queries }

func (r ledgerRepo) Post(ctx context.Context, t domain.LedgerTransaction) error {
	if err := t.Validate(); err != nil {
		return err
	}
	if err := r.q.InsertLedgerTransaction(ctx, sqlcgen.InsertLedgerTransactionParams{
		ID: t.ID, Kind: string(t.Kind), PaymentID: t.PaymentID, Currency: t.Currency, CreatedAt: t.CreatedAt,
	}); err != nil {
		return mapErr(err, "ledger transaction")
	}
	entries := make([]sqlcgen.InsertLedgerEntriesParams, len(t.Entries))
	for i, e := range t.Entries {
		accountID, err := r.accountID(ctx, e.Account, t.Currency, t.CreatedAt)
		if err != nil {
			return err
		}
		entries[i] = sqlcgen.InsertLedgerEntriesParams{TransactionID: t.ID, AccountID: accountID, Currency: t.Currency, Amount: e.Amount}
	}
	_, err := r.q.InsertLedgerEntries(ctx, entries)
	return mapErr(err, "ledger entries")
}

// accountID returns the account for (code, currency), creating it on first use.
func (r ledgerRepo) accountID(ctx context.Context, code domain.AccountCode, currency string, now time.Time) (uuid.UUID, error) {
	params := sqlcgen.GetLedgerAccountIDParams{Code: string(code), Currency: currency}
	id, err := r.q.GetLedgerAccountID(ctx, params)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, mapErr(err, "ledger account")
	}
	if err := r.q.InsertLedgerAccountIfAbsent(ctx, sqlcgen.InsertLedgerAccountIfAbsentParams{
		ID: uuid.Must(uuid.NewV7()), Code: string(code), Currency: currency,
		Type: string(domain.AccountTypes[code]), CreatedAt: now,
	}); err != nil {
		return uuid.Nil, mapErr(err, "ledger account")
	}
	// A new statement sees rows committed meanwhile (READ COMMITTED), including a concurrent insert.
	id, err = r.q.GetLedgerAccountID(ctx, params)
	return id, mapErr(err, "ledger account")
}

func (r ledgerRepo) Balances(ctx context.Context) ([]app.AccountBalance, error) {
	rows, err := r.q.ListAccountBalances(ctx)
	if err != nil {
		return nil, mapErr(err, "ledger balances")
	}
	out := make([]app.AccountBalance, len(rows))
	for i, row := range rows {
		out[i] = app.AccountBalance{
			Code: domain.AccountCode(row.Code), Currency: row.Currency, Type: domain.AccountType(row.Type),
			Balance: row.Balance, Entries: row.EntryCount,
		}
	}
	return out, nil
}

func (r ledgerRepo) CountUnbalanced(ctx context.Context) (int64, error) {
	n, err := r.q.CountUnbalancedTransactions(ctx)
	return n, mapErr(err, "ledger")
}
