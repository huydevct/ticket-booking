package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Sign convention: a debit is a positive amount, a credit a negative one, so every
// balanced transaction sums to exactly 0 and the sum over the whole ledger is always 0.
//
// Normal balances: asset and expense accounts are normally debit (positive);
// liability, equity and revenue accounts are normally credit (negative).

// AccountType is the accounting class of an account.
type AccountType string

// Account types.
const (
	AccountAsset     AccountType = "asset"
	AccountLiability AccountType = "liability"
	AccountEquity    AccountType = "equity"
	AccountRevenue   AccountType = "revenue"
	AccountExpense   AccountType = "expense"
)

// AccountCode names a ledger account. Accounts exist once per currency.
type AccountCode string

// System accounts.
const (
	// AccountBankClearing is money the bank has collected for us (asset).
	AccountBankClearing AccountCode = "bank_clearing"
	// AccountTicketSales is income from tickets (revenue).
	AccountTicketSales AccountCode = "ticket_sales"
)

// AccountTypes maps every system account to its type.
var AccountTypes = map[AccountCode]AccountType{
	AccountBankClearing: AccountAsset,
	AccountTicketSales:  AccountRevenue,
}

// TransactionKind is why money moved.
type TransactionKind string

// Transaction kinds.
const (
	TxCharge TransactionKind = "charge"
	TxRefund TransactionKind = "refund"
)

// Entry is one line of a ledger transaction.
type Entry struct {
	Account AccountCode
	Amount  int64 // debit > 0, credit < 0
}

// LedgerTransaction is a set of entries that move money between accounts and sum to zero.
type LedgerTransaction struct {
	ID        uuid.UUID
	Kind      TransactionKind
	PaymentID uuid.UUID
	Currency  string
	Entries   []Entry
	CreatedAt time.Time
}

// ErrUnbalanced is returned for a transaction whose entries do not sum to zero.
var ErrUnbalanced = errors.New("ledger transaction is unbalanced")

// Validate checks the double-entry invariants. The database checks them again at commit.
func (t *LedgerTransaction) Validate() error {
	if len(t.Entries) < 2 {
		return fmt.Errorf("%w: %d entries, need at least 2", ErrUnbalanced, len(t.Entries))
	}
	var sum int64
	for _, e := range t.Entries {
		if e.Amount == 0 {
			return fmt.Errorf("ledger transaction %s: zero entry on %s", t.ID, e.Account)
		}
		if e.Amount > MaxAmount || e.Amount < -MaxAmount {
			return fmt.Errorf("ledger transaction %s: entry amount out of range", t.ID)
		}
		if _, ok := AccountTypes[e.Account]; !ok {
			return fmt.Errorf("ledger transaction %s: unknown account %q", t.ID, e.Account)
		}
		sum += e.Amount // cannot overflow: |amount| <= 10^15 and there are only a few entries
	}
	if sum != 0 {
		return fmt.Errorf("%w: entries sum to %d", ErrUnbalanced, sum)
	}
	return nil
}

// ChargeTransaction books a succeeded charge: the bank holds the money (debit bank_clearing)
// and we earned it (credit ticket_sales).
func ChargeTransaction(id uuid.UUID, p *Payment, now time.Time) LedgerTransaction {
	return LedgerTransaction{
		ID: id, Kind: TxCharge, PaymentID: p.ID, Currency: p.Amount.Currency, CreatedAt: now,
		Entries: []Entry{
			{Account: AccountBankClearing, Amount: p.Amount.Amount},
			{Account: AccountTicketSales, Amount: -p.Amount.Amount},
		},
	}
}

// RefundTransaction reverses a charge. The original entries are never modified.
func RefundTransaction(id uuid.UUID, p *Payment, now time.Time) LedgerTransaction {
	return LedgerTransaction{
		ID: id, Kind: TxRefund, PaymentID: p.ID, Currency: p.Amount.Currency, CreatedAt: now,
		Entries: []Entry{
			{Account: AccountTicketSales, Amount: p.Amount.Amount},
			{Account: AccountBankClearing, Amount: -p.Amount.Amount},
		},
	}
}
