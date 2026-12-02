package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
)

// This file holds the payment side of the checkout saga (orchestrated by booking): booking sends
// commands (ChargeRequested, RefundRequested) through Kafka; payment answers with events
// (PaymentSucceeded, PaymentFailed, PaymentRefunded) through its outbox.
//
// Commands are delivered at least once and may be re-sent by the saga after a timeout, so every
// handler is idempotent: there is one payment per order (order_id is the key), and a command for
// a payment whose outcome is already known just announces that outcome again.

// HandleChargeRequested charges an order, once.
//
// Errors: domain validation/conflict errors are permanent (the command can never succeed);
// ErrOutcomeUnknown and context errors are transient (retry later — the bank call is idempotent).
func (s *Service) HandleChargeRequested(ctx context.Context, in ChargeInput) error {
	p, err := s.repos.Payments.GetByOrderID(ctx, in.OrderID)
	switch {
	case err == nil && p.IsFinal():
		if !p.Matches(in.CustomerID, in.Amount) {
			return domain.Conflict("the order was already charged with a different customer or amount")
		}
		// A re-sent command (the saga timed out waiting): the outcome is known, say it again.
		return s.announce(ctx, p)
	case err != nil && !errors.Is(err, domain.ErrNotFound):
		return err
	}
	// New or pending: Charge settles it, and settle publishes the outcome in its transaction.
	_, err = s.Charge(ctx, in)
	return err
}

// RefundInput asks to give back the money of an order (the saga is compensating).
type RefundInput struct {
	OrderID    uuid.UUID
	CustomerID uuid.UUID
	Amount     domain.Money
	Reason     string
}

// HandleRefundRequested makes sure the customer ends up not charged for an order:
//
//   - succeeded → refund at the bank (settle publishes PaymentRefunded)
//   - failed / refunded → nothing to do; announce the outcome again
//   - no payment at all (the charge command never arrived, or is still waiting in a retry topic)
//     → record a "cancelled" tombstone and announce PaymentFailed. The tombstone makes a late
//     ChargeRequested a no-op instead of charging a customer whose order is already failed.
//   - pending (an earlier bank call's outcome is unknown) → do nothing now: reconciliation settles
//     the payment, and the saga sends the refund request again later.
func (s *Service) HandleRefundRequested(ctx context.Context, in RefundInput) error {
	p, created, err := s.cancelIfAbsent(ctx, in)
	if err != nil || created {
		return err
	}
	switch p.Status {
	case domain.PaymentSucceeded:
		_, err := s.Refund(ctx, in.OrderID)
		return err
	case domain.PaymentFailed, domain.PaymentRefunded:
		return s.announce(ctx, p)
	case domain.PaymentPending:
		s.logger.InfoContext(ctx, "refund deferred: the charge outcome is not known yet; the saga will ask again",
			slog.String("payment_id", p.ID.String()), slog.String("order_id", p.OrderID.String()))
		return nil
	default:
		return fmt.Errorf("payment %s has unknown status %q", p.ID, p.Status)
	}
}

// cancelIfAbsent returns the payment of the order, creating a cancelled tombstone (and announcing
// it, same transaction) if there is none. created reports whether the tombstone was created now.
func (s *Service) cancelIfAbsent(ctx context.Context, in RefundInput) (domain.Payment, bool, error) {
	p, err := s.repos.Payments.GetByOrderID(ctx, in.OrderID)
	if !errors.Is(err, domain.ErrNotFound) {
		return p, false, err
	}
	now := s.clock.Now()
	tomb, err := domain.NewPayment(newID(), in.OrderID, in.CustomerID, in.Amount, now)
	if err != nil {
		return domain.Payment{}, false, err
	}
	if err := tomb.Fail(domain.FailureCancelled, now); err != nil {
		return domain.Payment{}, false, err
	}
	var stored domain.Payment
	var created bool
	err = s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		// GetOrCreate: a charge for the same order created concurrently wins, and we handle that one.
		var err error
		if stored, created, err = repos.Payments.GetOrCreate(ctx, tomb); err != nil || !created {
			return err
		}
		return repos.Events.Publish(ctx, stored)
	})
	if created {
		s.logger.InfoContext(ctx, "order cancelled before any charge: recorded a tombstone",
			slog.String("order_id", in.OrderID.String()), slog.String("reason", in.Reason))
	}
	return stored, created, err
}

// announce publishes the current outcome of a final payment again.
func (s *Service) announce(ctx context.Context, p domain.Payment) error {
	return s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		return repos.Events.Publish(ctx, p)
	})
}

// abandon fails a pending payment the bank never saw and announces it, in one transaction.
func (s *Service) abandon(ctx context.Context, id uuid.UUID, cutoff, now time.Time) (bool, error) {
	var ok bool
	err := s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		var err error
		if ok, err = repos.Payments.Abandon(ctx, id, cutoff, now); err != nil || !ok {
			return err
		}
		p, err := repos.Payments.Get(ctx, id)
		if err != nil {
			return err
		}
		return repos.Events.Publish(ctx, p)
	})
	return ok, err
}
