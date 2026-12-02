package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
)

var now = time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)

func vnd(t *testing.T, amount int64) domain.Money {
	t.Helper()
	m, err := domain.NewMoney(amount, "VND")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func newPayment(t *testing.T) domain.Payment {
	t.Helper()
	p, err := domain.NewPayment(uuid.New(), uuid.New(), uuid.New(), vnd(t, 1_500_000), now)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNewMoney(t *testing.T) {
	tests := []struct {
		amount   int64
		currency string
		ok       bool
	}{
		{1, "VND", true},
		{domain.MaxAmount, "USD", true},
		{0, "VND", false},
		{-5, "VND", false},
		{domain.MaxAmount + 1, "VND", false},
		{100, "vnd", false},
		{100, "VNDX", false},
		{100, "", false},
	}
	for _, tt := range tests {
		_, err := domain.NewMoney(tt.amount, tt.currency)
		if (err == nil) != tt.ok {
			t.Errorf("NewMoney(%d, %q) err = %v, want ok=%v", tt.amount, tt.currency, err, tt.ok)
		}
		if err != nil && !errors.Is(err, domain.ErrValidation) {
			t.Errorf("NewMoney error is not a validation error: %v", err)
		}
	}
}

func TestNewPaymentValidation(t *testing.T) {
	if _, err := domain.NewPayment(uuid.New(), uuid.Nil, uuid.Nil, vnd(t, 1), now); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("err = %v, want validation error", err)
	}
	p := newPayment(t)
	if p.Status != domain.PaymentPending || p.IsFinal() {
		t.Fatalf("new payment status = %s", p.Status)
	}
}

func TestPaymentTransitions(t *testing.T) {
	t.Run("pending → succeeded → refunded", func(t *testing.T) {
		p := newPayment(t)
		if err := p.Succeed("ch_1", now); err != nil {
			t.Fatal(err)
		}
		if err := p.Succeed("ch_1", now); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("second Succeed err = %v, want conflict", err)
		}
		if err := p.Fail("declined", now); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("Fail after success err = %v, want conflict", err)
		}
		if err := p.Refund(now); err != nil || p.Status != domain.PaymentRefunded {
			t.Fatalf("Refund err = %v, status = %s", err, p.Status)
		}
		if err := p.Refund(now); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("second Refund err = %v, want conflict", err)
		}
	})

	t.Run("pending cannot be refunded", func(t *testing.T) {
		p := newPayment(t)
		if err := p.Refund(now); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("err = %v, want conflict", err)
		}
	})

	t.Run("failed can be healed to succeeded by the bank's truth", func(t *testing.T) {
		p := newPayment(t)
		if err := p.Fail(domain.FailureAbandoned, now); err != nil {
			t.Fatal(err)
		}
		if err := p.Succeed("ch_2", now); err != nil {
			t.Fatal(err)
		}
		if p.FailureReason != "" || p.BankChargeID != "ch_2" {
			t.Fatalf("healed payment = %+v", p)
		}
	})

	t.Run("matches", func(t *testing.T) {
		p := newPayment(t)
		if !p.Matches(p.CustomerID, p.Amount) {
			t.Fatal("identical request does not match")
		}
		if p.Matches(p.CustomerID, vnd(t, 1)) || p.Matches(uuid.New(), p.Amount) {
			t.Fatal("different request matches")
		}
	})
}

func TestLedgerTransactions(t *testing.T) {
	p := newPayment(t)
	charge := domain.ChargeTransaction(uuid.New(), &p, now)
	refund := domain.RefundTransaction(uuid.New(), &p, now)
	for _, tx := range []domain.LedgerTransaction{charge, refund} {
		if err := tx.Validate(); err != nil {
			t.Fatalf("%s: %v", tx.Kind, err)
		}
	}

	// A charge followed by its refund leaves every account at zero.
	balances := map[domain.AccountCode]int64{}
	for _, tx := range []domain.LedgerTransaction{charge, refund} {
		for _, e := range tx.Entries {
			balances[e.Account] += e.Amount
		}
	}
	for acc, b := range balances {
		if b != 0 {
			t.Errorf("balance of %s after charge+refund = %d, want 0", acc, b)
		}
	}
	if charge.Entries[0].Account != domain.AccountBankClearing || charge.Entries[0].Amount != p.Amount.Amount {
		t.Errorf("charge must debit bank_clearing: %+v", charge.Entries)
	}
}

func TestLedgerValidateRejects(t *testing.T) {
	base := domain.LedgerTransaction{ID: uuid.New(), Kind: domain.TxCharge, Currency: "VND"}
	tests := map[string][]domain.Entry{
		"single entry": {{Account: domain.AccountBankClearing, Amount: 10}},
		"unbalanced": {
			{Account: domain.AccountBankClearing, Amount: 10},
			{Account: domain.AccountTicketSales, Amount: -9},
		},
		"zero entry": {
			{Account: domain.AccountBankClearing, Amount: 0},
			{Account: domain.AccountTicketSales, Amount: 0},
		},
		"unknown account": {
			{Account: "petty_cash", Amount: 10},
			{Account: domain.AccountTicketSales, Amount: -10},
		},
	}
	for name, entries := range tests {
		tx := base
		tx.Entries = entries
		if err := tx.Validate(); err == nil {
			t.Errorf("%s: Validate accepted %+v", name, entries)
		}
	}
	tx := base
	tx.Entries = tests["unbalanced"]
	if err := tx.Validate(); !errors.Is(err, domain.ErrUnbalanced) {
		t.Errorf("unbalanced err = %v, want ErrUnbalanced", err)
	}
}
