package domain

import (
	"fmt"
	"time"

	"github.com/google/uuid"
)

// SagaState is the state of the checkout saga of one order (orchestrated by booking).
//
//	awaiting_payment ──PaymentSucceeded──▶ completed      (order confirmed, seats sold)
//	      │ ├─────────PaymentFailed──────▶ aborted        (order failed, seats released; nothing to undo)
//	      │ └─timeout: re-send ChargeRequested, up to the max attempts
//	      └──timeout, attempts used up ──▶ compensating ──Refunded / Failed──▶ compensated
//	                                       (order failed, seats released, RefundRequested sent;
//	                                        re-sent on every timeout until payment answers)
type SagaState string

// Saga states.
const (
	SagaAwaitingPayment SagaState = "awaiting_payment"
	SagaCompleted       SagaState = "completed"
	SagaAborted         SagaState = "aborted"
	SagaCompensating    SagaState = "compensating"
	SagaCompensated     SagaState = "compensated"
)

// Saga is the persisted state of one checkout. It is the single place that decides what the next
// step is, so every message — including late, duplicate or out-of-order ones — is applied to it.
type Saga struct {
	OrderID       uuid.UUID
	State         SagaState
	Attempts      int       // how many times the current step's command was sent
	DeadlineAt    time.Time // when the current step times out
	PaymentID     string
	FailureReason string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// NewSaga starts a checkout: the charge command was just sent.
func NewSaga(orderID uuid.UUID, deadline, now time.Time) Saga {
	return Saga{OrderID: orderID, State: SagaAwaitingPayment, Attempts: 1, DeadlineAt: deadline, CreatedAt: now, UpdatedAt: now}
}

// IsActive reports whether the saga still waits for an answer.
func (s *Saga) IsActive() bool {
	return s.State == SagaAwaitingPayment || s.State == SagaCompensating
}

// IsDue reports whether the current step has timed out.
func (s *Saga) IsDue(now time.Time) bool { return s.IsActive() && !now.Before(s.DeadlineAt) }

// Complete records a successful payment.
func (s *Saga) Complete(paymentID string, now time.Time) error {
	if err := s.require(SagaAwaitingPayment, "complete"); err != nil {
		return err
	}
	s.State, s.PaymentID, s.UpdatedAt = SagaCompleted, paymentID, now
	return nil
}

// Abort records a failed payment: nothing was charged, so nothing has to be undone.
func (s *Saga) Abort(reason string, now time.Time) error {
	if err := s.require(SagaAwaitingPayment, "abort"); err != nil {
		return err
	}
	s.State, s.FailureReason, s.UpdatedAt = SagaAborted, reason, now
	return nil
}

// Compensate starts undoing the checkout (refund); deadline is when to re-send the refund.
func (s *Saga) Compensate(reason string, deadline, now time.Time) error {
	if err := s.require(SagaAwaitingPayment, "compensate"); err != nil {
		return err
	}
	s.State, s.FailureReason, s.Attempts, s.DeadlineAt, s.UpdatedAt = SagaCompensating, reason, 1, deadline, now
	return nil
}

// Compensated records that payment confirmed the money is back (or was never taken).
func (s *Saga) Compensated(now time.Time) error {
	if err := s.require(SagaCompensating, "finish compensating"); err != nil {
		return err
	}
	s.State, s.UpdatedAt = SagaCompensated, now
	return nil
}

// Retry records that the current step's command was sent again.
func (s *Saga) Retry(deadline, now time.Time) error {
	if !s.IsActive() {
		return Conflict(fmt.Sprintf("saga is %s; only running sagas can retry a step", s.State))
	}
	s.Attempts++
	s.DeadlineAt, s.UpdatedAt = deadline, now
	return nil
}

func (s *Saga) require(state SagaState, action string) error {
	if s.State != state {
		return Conflict(fmt.Sprintf("saga is %s; cannot %s", s.State, action))
	}
	return nil
}
