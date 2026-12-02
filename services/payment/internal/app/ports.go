// Package app contains the use cases of the payment service (charge, refund, reconcile).
// It talks to the database and the bank only through the ports declared here.
package app

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
)

// PaymentRepository persists payments.
type PaymentRepository interface {
	// GetOrCreate inserts p unless its order already has a payment, and returns the stored payment
	// and whether it was created now.
	GetOrCreate(ctx context.Context, p domain.Payment) (domain.Payment, bool, error)
	Get(ctx context.Context, id uuid.UUID) (domain.Payment, error)
	GetForUpdate(ctx context.Context, id uuid.UUID) (domain.Payment, error)
	GetByOrderID(ctx context.Context, orderID uuid.UUID) (domain.Payment, error)
	// StartAttempt records a call to the bank (attempts+1, updated_at=now). It returns ErrNotPending
	// when the payment is no longer pending.
	StartAttempt(ctx context.Context, id uuid.UUID, now time.Time) (domain.Payment, error)
	Update(ctx context.Context, p domain.Payment) error
	// Abandon fails a pending payment not touched since cutoff. It reports whether it did.
	Abandon(ctx context.Context, id uuid.UUID, cutoff, now time.Time) (bool, error)
	// ListStalePending returns up to limit pending payments not touched since cutoff, oldest first.
	ListStalePending(ctx context.Context, cutoff time.Time, limit int) ([]domain.Payment, error)
	// ListSettledSince returns succeeded and refunded payments created since the given time.
	ListSettledSince(ctx context.Context, since time.Time) ([]domain.Payment, error)
	// ExpectedClearing returns, per currency, the sum of succeeded payments.
	ExpectedClearing(ctx context.Context) (map[string]int64, error)
}

// ErrNotPending is returned by PaymentRepository.StartAttempt for a payment that is no longer pending.
var ErrNotPending = errors.New("payment is not pending")

// AccountBalance is a ledger account with its balance computed from the entries.
type AccountBalance struct {
	Code     domain.AccountCode
	Currency string
	Type     domain.AccountType
	Balance  int64
	Entries  int64
}

// LedgerRepository appends to the double-entry ledger.
type LedgerRepository interface {
	// Post records a balanced transaction, creating its accounts if needed. It returns
	// ErrAlreadyPosted if the payment already has a transaction of the same kind.
	Post(ctx context.Context, t domain.LedgerTransaction) error
	Balances(ctx context.Context) ([]AccountBalance, error)
	// CountUnbalanced returns how many transactions do not have >= 2 entries summing to 0 (always 0).
	CountUnbalanced(ctx context.Context) (int64, error)
}

// ErrAlreadyPosted is returned by LedgerRepository.Post for a duplicate (payment, kind).
var ErrAlreadyPosted = errors.New("ledger transaction already posted")

// PaymentEvents announces payment outcomes to the checkout saga (PaymentSucceeded, PaymentFailed,
// PaymentRefunded). It writes to the transactional outbox, so the event is stored if and only if
// the status change it describes is committed. Only usable inside UnitOfWork.Do.
type PaymentEvents interface {
	// Publish announces the current status of p, which must be final (succeeded, failed, refunded).
	Publish(ctx context.Context, p domain.Payment) error
}

// Repositories groups the repositories, bound to the pool or to one transaction.
type Repositories struct {
	Payments PaymentRepository
	Ledger   LedgerRepository
	Events   PaymentEvents // transaction only
}

// UnitOfWork runs fn in one database transaction (commit on nil, rollback otherwise).
type UnitOfWork interface {
	Do(ctx context.Context, fn func(ctx context.Context, repos Repositories) error) error
}

// BankChargeStatus is the state of a charge at the bank.
type BankChargeStatus string

// Bank charge statuses.
const (
	BankSucceeded BankChargeStatus = "succeeded"
	BankDeclined  BankChargeStatus = "declined"
	BankRefunded  BankChargeStatus = "refunded"
)

// BankCharge is a charge as the bank knows it.
type BankCharge struct {
	ID          string
	Key         string // our idempotency key = payment ID
	Amount      domain.Money
	Status      BankChargeStatus
	DeclineCode string
	CreatedAt   time.Time
}

// Bank is the card acquirer. Every operation is idempotent per key.
//
// Errors: ErrBankChargeNotFound, ErrBankUnavailable (retries exhausted or circuit open: the outcome
// of a charge is UNKNOWN), or a context error when the caller's deadline passed (also unknown).
type Bank interface {
	Charge(ctx context.Context, key string, amount domain.Money) (BankCharge, error)
	Refund(ctx context.Context, key string) (BankCharge, error)
	GetCharge(ctx context.Context, key string) (BankCharge, error)
	ListCharges(ctx context.Context, since time.Time) ([]BankCharge, error)
}

// Bank errors.
var (
	ErrBankChargeNotFound = errors.New("bank: charge not found")
	ErrBankUnavailable    = errors.New("bank unavailable")
)

// Clock returns the current time.
type Clock interface {
	Now() time.Time
}

func newID() uuid.UUID { return uuid.Must(uuid.NewV7()) }
