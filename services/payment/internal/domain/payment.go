package domain

import (
	"fmt"
	"time"

	"github.com/google/uuid"
)

// PaymentStatus is the lifecycle state of a payment.
//
//	pending ──bank ok───▶ succeeded ──refund──▶ refunded
//	   └─────declined───▶ failed
//	   └─────abandoned──▶ failed (the bank never saw it)
//
// failed → succeeded is also allowed, but only to follow the bank: reconciliation found that a
// payment we had given up on was in fact charged. The bank is the source of truth for money movement.
type PaymentStatus string

// Payment statuses.
const (
	PaymentPending   PaymentStatus = "pending"
	PaymentSucceeded PaymentStatus = "succeeded"
	PaymentFailed    PaymentStatus = "failed"
	PaymentRefunded  PaymentStatus = "refunded"
)

// Failure reasons set by the payment service itself (bank decline codes are the others).
const (
	// FailureAbandoned: a payment that never reached the bank, given up by reconciliation.
	FailureAbandoned = "abandoned"
	// FailureCancelled: the order was cancelled before it was ever charged (the checkout saga asked
	// for a refund of a charge we never received). The payment is a tombstone: a charge request
	// arriving later for the same order finds it and is not executed.
	FailureCancelled = "cancelled"
)

// Payment is the charge of one order. Its ID is the idempotency key sent to the bank.
type Payment struct {
	ID            uuid.UUID
	OrderID       uuid.UUID
	CustomerID    uuid.UUID
	Amount        Money
	Status        PaymentStatus
	FailureReason string // set when failed
	BankChargeID  string // set once the bank charged
	Attempts      int
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// NewPayment validates the input and returns a pending payment.
func NewPayment(id, orderID, customerID uuid.UUID, amount Money, now time.Time) (Payment, error) {
	var problems []string
	if orderID == uuid.Nil {
		problems = append(problems, "order_id: is required")
	}
	if customerID == uuid.Nil {
		problems = append(problems, "customer_id: is required")
	}
	if len(problems) > 0 {
		return Payment{}, Invalid(problems...)
	}
	return Payment{
		ID: id, OrderID: orderID, CustomerID: customerID, Amount: amount,
		Status: PaymentPending, CreatedAt: now, UpdatedAt: now,
	}, nil
}

// Matches reports whether a repeated charge request is the same as the one that created p.
func (p *Payment) Matches(customerID uuid.UUID, amount Money) bool {
	return p.CustomerID == customerID && p.Amount == amount
}

// IsFinal reports whether the outcome of the charge is known.
func (p *Payment) IsFinal() bool { return p.Status != PaymentPending }

// Succeed records that the bank charged the payment.
func (p *Payment) Succeed(bankChargeID string, now time.Time) error {
	if p.Status != PaymentPending && p.Status != PaymentFailed {
		return Conflict(fmt.Sprintf("payment is %s; only pending or failed payments can succeed", p.Status))
	}
	if bankChargeID == "" {
		return fmt.Errorf("succeed payment %s: empty bank charge id", p.ID)
	}
	p.Status, p.FailureReason, p.BankChargeID, p.UpdatedAt = PaymentSucceeded, "", bankChargeID, now
	return nil
}

// Fail records that the payment will not be charged (declined or abandoned).
func (p *Payment) Fail(reason string, now time.Time) error {
	if p.Status != PaymentPending {
		return Conflict(fmt.Sprintf("payment is %s; only pending payments can fail", p.Status))
	}
	if reason == "" {
		reason = "unknown"
	}
	p.Status, p.FailureReason, p.UpdatedAt = PaymentFailed, reason, now
	return nil
}

// Refund records that the bank returned the money.
func (p *Payment) Refund(now time.Time) error {
	if p.Status != PaymentSucceeded {
		return Conflict(fmt.Sprintf("payment is %s; only succeeded payments can be refunded", p.Status))
	}
	p.Status, p.UpdatedAt = PaymentRefunded, now
	return nil
}
