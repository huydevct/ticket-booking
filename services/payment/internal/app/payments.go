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

// ErrOutcomeUnknown means the bank could not be reached or did not answer in time, so we do not know
// whether the customer was charged. The payment stays pending; repeating the call is safe
// (same idempotency key) and reconciliation settles it eventually.
var ErrOutcomeUnknown = errors.New("payment outcome unknown")

// ServiceConfig configures the payment Service.
type ServiceConfig struct {
	// MaxCallDuration caps a Charge/Refund call when the caller sent no deadline (or a longer one).
	MaxCallDuration time.Duration
	// SettleTimeout bounds the database write that records the bank's answer. It runs even if the
	// caller's deadline has passed: once the bank charged, we must remember it.
	SettleTimeout time.Duration
}

// Service charges and refunds payments.
type Service struct {
	repos  Repositories
	uow    UnitOfWork
	bank   Bank
	clock  Clock
	logger *slog.Logger
	cfg    ServiceConfig
}

// NewService builds a Service.
func NewService(repos Repositories, uow UnitOfWork, bank Bank, clk Clock, logger *slog.Logger, cfg ServiceConfig) *Service {
	if cfg.MaxCallDuration <= 0 {
		cfg.MaxCallDuration = 10 * time.Second
	}
	if cfg.SettleTimeout <= 0 {
		cfg.SettleTimeout = 5 * time.Second
	}
	return &Service{repos: repos, uow: uow, bank: bank, clock: clk, logger: logger, cfg: cfg}
}

// ChargeInput asks to charge a customer for an order.
type ChargeInput struct {
	OrderID    uuid.UUID
	CustomerID uuid.UUID
	Amount     domain.Money
}

// Charge charges the customer once per order.
//
// The result is the payment with its outcome — a declined charge is a normal result (status failed),
// not an error. Errors mean the outcome is not known yet (ErrOutcomeUnknown, context errors) or the
// request is invalid / conflicts with an earlier charge of the same order.
func (s *Service) Charge(ctx context.Context, in ChargeInput) (domain.Payment, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.MaxCallDuration) // keeps the shorter of the two deadlines
	defer cancel()

	now := s.clock.Now()
	p, err := domain.NewPayment(newID(), in.OrderID, in.CustomerID, in.Amount, now)
	if err != nil {
		return domain.Payment{}, err
	}
	stored, created, err := s.repos.Payments.GetOrCreate(ctx, p)
	if err != nil {
		return domain.Payment{}, err
	}
	if !created && !stored.Matches(in.CustomerID, in.Amount) {
		return domain.Payment{}, domain.Conflict("the order was already charged with a different customer or amount")
	}
	if stored.IsFinal() {
		return stored, nil // replay: the outcome is known, never call the bank again
	}

	attempt, err := s.repos.Payments.StartAttempt(ctx, stored.ID, now)
	if errors.Is(err, ErrNotPending) {
		return s.repos.Payments.Get(ctx, stored.ID) // settled concurrently
	}
	if err != nil {
		return domain.Payment{}, err
	}

	charge, err := s.bank.Charge(ctx, attempt.ID.String(), attempt.Amount)
	if err != nil {
		return attempt, s.unknown(ctx, "charge", attempt, err)
	}
	return s.settle(ctx, attempt.ID, charge)
}

// Refund refunds a succeeded payment. Refunding a refunded payment returns it unchanged.
func (s *Service) Refund(ctx context.Context, orderID uuid.UUID) (domain.Payment, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.MaxCallDuration)
	defer cancel()

	p, err := s.repos.Payments.GetByOrderID(ctx, orderID)
	if err != nil {
		return domain.Payment{}, err
	}
	switch p.Status {
	case domain.PaymentRefunded:
		return p, nil
	case domain.PaymentSucceeded:
	case domain.PaymentPending, domain.PaymentFailed:
		return domain.Payment{}, domain.Conflict(fmt.Sprintf("payment is %s; only succeeded payments can be refunded", p.Status))
	}
	charge, err := s.bank.Refund(ctx, p.ID.String())
	if err != nil {
		return p, s.unknown(ctx, "refund", p, err)
	}
	return s.settle(ctx, p.ID, charge)
}

// GetByOrder returns the payment of an order.
func (s *Service) GetByOrder(ctx context.Context, orderID uuid.UUID) (domain.Payment, error) {
	return s.repos.Payments.GetByOrderID(ctx, orderID)
}

// unknown logs and classifies a bank error whose outcome we do not know.
func (s *Service) unknown(ctx context.Context, op string, p domain.Payment, err error) error {
	s.logger.WarnContext(ctx, "bank outcome unknown; payment left as is for retry/reconciliation",
		slog.String("op", op), slog.String("payment_id", p.ID.String()), slog.String("order_id", p.OrderID.String()),
		slog.Any("error", err))
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, ErrBankUnavailable) {
		return fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
	}
	return err
}

// settle records what the bank says about a payment: status change, ledger postings and the
// outcome event (outbox), in one transaction. It is idempotent and is used by Charge, Refund and reconciliation alike.
//
// It runs detached from the caller's cancellation: if the bank charged the customer, losing that
// fact because our caller timed out a millisecond later would leave money unaccounted for.
func (s *Service) settle(ctx context.Context, paymentID uuid.UUID, charge BankCharge) (domain.Payment, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.SettleTimeout)
	defer cancel()

	var out domain.Payment
	err := s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		p, err := repos.Payments.GetForUpdate(ctx, paymentID)
		if err != nil {
			return err
		}
		if charge.Amount != p.Amount {
			return fmt.Errorf("bank charge %s is %s but payment %s is %s", charge.ID, charge.Amount, p.ID, p.Amount)
		}
		now := s.clock.Now()
		changed := false

		if charge.Status == BankSucceeded || charge.Status == BankRefunded {
			if p.Status == domain.PaymentPending || p.Status == domain.PaymentFailed {
				if err := p.Succeed(charge.ID, now); err != nil {
					return err
				}
				if err := repos.Ledger.Post(ctx, domain.ChargeTransaction(newID(), &p, now)); err != nil {
					return err
				}
				changed = true
			}
		}
		switch charge.Status {
		case BankRefunded:
			if p.Status == domain.PaymentSucceeded {
				if err := p.Refund(now); err != nil {
					return err
				}
				if err := repos.Ledger.Post(ctx, domain.RefundTransaction(newID(), &p, now)); err != nil {
					return err
				}
				changed = true
			}
		case BankDeclined:
			if p.Status == domain.PaymentPending {
				if err := p.Fail(charge.DeclineCode, now); err != nil {
					return err
				}
				changed = true
			}
		case BankSucceeded:
		}
		if changed {
			if err := repos.Payments.Update(ctx, p); err != nil {
				return err
			}
			// Same transaction: the saga hears about the change exactly when it is committed.
			if err := repos.Events.Publish(ctx, p); err != nil {
				return err
			}
		}
		out = p
		return nil
	})
	return out, err
}

// Balances returns every ledger account with its balance recomputed from the entries.
func (s *Service) Balances(ctx context.Context) ([]AccountBalance, error) {
	return s.repos.Ledger.Balances(ctx)
}
