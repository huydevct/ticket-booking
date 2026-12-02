package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// SagaConfig configures the checkout saga.
type SagaConfig struct {
	// StepTimeout is how long a step waits for payment's answer before acting (ask payment, re-send
	// the command, or give up and compensate).
	StepTimeout time.Duration
	// MaxAttempts is how many times ChargeRequested is sent before the saga gives up and compensates.
	MaxAttempts int
}

func (c SagaConfig) validate() error {
	if c.StepTimeout <= 0 || c.MaxAttempts < 1 {
		return errors.New("saga: step timeout must be positive and max attempts at least 1")
	}
	return nil
}

// holdFor is how long the seats stay held once the checkout starts: every charge attempt, plus one
// step of slack for a late timeout check. If the hold still runs out (the worker was down), a late
// payment finds the seats gone and is refunded (seats_lost).
func (c SagaConfig) holdFor() time.Duration {
	return c.StepTimeout * time.Duration(c.MaxAttempts+1)
}

// compensationRetryAfter spaces out refund re-sends: 1, 2, 3 … up to 10 steps apart.
func (c SagaConfig) compensationRetryAfter(attempts int) time.Duration {
	return c.StepTimeout * time.Duration(min(attempts, 10))
}

// PaymentOutcome is what a payment event says happened.
type PaymentOutcome string

// Payment outcomes.
const (
	OutcomeSucceeded PaymentOutcome = "succeeded"
	OutcomeFailed    PaymentOutcome = "failed"
	OutcomeRefunded  PaymentOutcome = "refunded"
)

// PaymentEvent is an event published by the payment service, already decoded.
type PaymentEvent struct {
	MessageID string // for deduplication
	OrderID   uuid.UUID
	PaymentID string
	Outcome   PaymentOutcome
	Reason    string // failure reason when failed
}

// SagaConsumer is the inbox name of the saga's event consumer.
const SagaConsumer = "booking.checkout-saga"

// SagaObserver is notified of every saga state change (metrics). Optional.
type SagaObserver interface {
	SagaTransition(from, to domain.SagaState)
}

// SagaService orchestrates the checkout saga of an order:
//
//	ConfirmOrder ─▶ ChargeRequested ─▶ payment ─▶ PaymentSucceeded ─▶ order confirmed, seats sold
//	                                           └▶ PaymentFailed ────▶ order failed, seats released
//	no answer in time ─▶ ask payment (gRPC) / re-send ChargeRequested ─▶ … attempts used up ─▶
//	order failed, seats released, RefundRequested (re-sent until payment answers)
//
// Every change is one database transaction (order + saga + outbox [+ inbox]), and every message is
// applied to the saga's current state, so duplicate, late and out-of-order messages are harmless.
type SagaService struct {
	repos    Repositories
	uow      UnitOfWork
	payments PaymentStatusReader // optional
	clock    Clock
	logger   *slog.Logger
	cfg      SagaConfig
	observer SagaObserver
}

// NewSagaService builds a SagaService. payments and observer may be nil.
func NewSagaService(repos Repositories, uow UnitOfWork, payments PaymentStatusReader, clk Clock, logger *slog.Logger,
	cfg SagaConfig, observer SagaObserver,
) (*SagaService, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &SagaService{repos: repos, uow: uow, payments: payments, clock: clk, logger: logger, cfg: cfg, observer: observer}, nil
}

// HandlePaymentEvent applies one payment event, exactly once per message ID (inbox).
func (s *SagaService) HandlePaymentEvent(ctx context.Context, ev PaymentEvent) error {
	return s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		fresh, err := repos.Inbox.Claim(ctx, SagaConsumer, ev.MessageID)
		if err != nil {
			return err
		}
		if !fresh {
			s.logger.DebugContext(ctx, "duplicate payment event ignored", slog.String("message_id", ev.MessageID))
			return nil
		}
		return s.apply(ctx, repos, ev.OrderID, func(st *step) error { return st.onPayment(ev) })
	})
}

// HandleTimeouts handles up to limit sagas whose current step timed out and returns how many.
func (s *SagaService) HandleTimeouts(ctx context.Context, limit int) (int, error) {
	ids, err := s.repos.Sagas.ListDue(ctx, s.clock.Now(), limit)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := s.timeout(ctx, id); err != nil {
			// One broken saga must not block the others; it is retried next round.
			s.logger.ErrorContext(ctx, "saga timeout handling failed", slog.String("order_id", id.String()), slog.Any("error", err))
		}
	}
	return len(ids), nil
}

func (s *SagaService) timeout(ctx context.Context, orderID uuid.UUID) error {
	saga, err := s.repos.Sagas.Get(ctx, orderID)
	if err != nil {
		return err
	}
	if !saga.IsDue(s.clock.Now()) {
		return nil
	}
	// Before re-sending or giving up, ask payment: the answer may simply be late (consumer down,
	// lag). This call is made outside the transaction — never hold row locks across the network.
	var known *PaymentResult
	if saga.State == domain.SagaAwaitingPayment && s.payments != nil {
		qctx, cancel := context.WithTimeout(ctx, min(s.cfg.StepTimeout, 5*time.Second))
		res, err := s.payments.GetPayment(qctx, orderID)
		cancel()
		switch {
		case err == nil:
			known = &res
		case errors.Is(err, domain.ErrNotFound):
		default:
			s.logger.WarnContext(ctx, "saga: payment status unknown", slog.String("order_id", orderID.String()), slog.Any("error", err))
		}
	}
	return s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		return s.apply(ctx, repos, orderID, func(st *step) error { return st.onTimeout(known) })
	})
}

// step is one saga transition in progress: the locked order and saga plus the transaction.
type step struct {
	svc   *SagaService
	ctx   context.Context
	repos Repositories
	order domain.Order
	saga  domain.Saga
	now   time.Time
	log   *slog.Logger
}

// apply locks the order, then the saga (always in that order), runs fn and saves both.
func (s *SagaService) apply(ctx context.Context, repos Repositories, orderID uuid.UUID, fn func(*step) error) error {
	o, err := repos.Orders.GetForUpdate(ctx, orderID)
	if errors.Is(err, domain.ErrNotFound) {
		s.logger.WarnContext(ctx, "saga: message for an unknown order ignored", slog.String("order_id", orderID.String()))
		return nil
	}
	if err != nil {
		return err
	}
	saga, err := repos.Sagas.GetForUpdate(ctx, orderID)
	if errors.Is(err, domain.ErrNotFound) {
		s.logger.WarnContext(ctx, "saga: message for an order without a saga ignored", slog.String("order_id", orderID.String()))
		return nil
	}
	if err != nil {
		return err
	}
	st := &step{
		svc: s, ctx: ctx, repos: repos, order: o, saga: saga, now: s.clock.Now(),
		log: s.logger.With(slog.String("order_id", orderID.String())),
	}
	before, orderBefore := saga, o.Status
	if err := fn(st); err != nil {
		return err
	}
	if st.saga == before && st.order.Status == orderBefore {
		return nil
	}
	if err := repos.Orders.Update(ctx, st.order); err != nil {
		return err
	}
	if err := repos.Sagas.Update(ctx, st.saga); err != nil {
		return err
	}
	if before.State != st.saga.State {
		st.log.InfoContext(ctx, "saga transition", slog.String("from", string(before.State)),
			slog.String("to", string(st.saga.State)), slog.String("order_status", string(st.order.Status)))
		if s.observer != nil {
			s.observer.SagaTransition(before.State, st.saga.State)
		}
	}
	return nil
}

// onPayment applies a payment event to the current state.
func (st *step) onPayment(ev PaymentEvent) error {
	switch st.saga.State {
	case domain.SagaAwaitingPayment:
		switch ev.Outcome {
		case OutcomeSucceeded:
			return st.complete(ev.PaymentID)
		case OutcomeFailed:
			return st.abort(ev.Reason)
		case OutcomeRefunded:
			// We never asked for a refund in this state (e.g. a manual refund): nothing to do.
			st.log.WarnContext(st.ctx, "saga: unexpected refund while awaiting payment ignored")
		}
	case domain.SagaCompensating:
		switch ev.Outcome {
		case OutcomeRefunded, OutcomeFailed: // money returned, or never taken
			return st.saga.Compensated(st.now)
		case OutcomeSucceeded:
			// The charge went through after we gave up. The refund command is already on its way
			// (and re-sent until answered), so the customer gets the money back.
			st.log.InfoContext(st.ctx, "saga: late payment success while compensating; refund pending")
		}
	case domain.SagaCompleted, domain.SagaAborted, domain.SagaCompensated:
		st.log.DebugContext(st.ctx, "saga: event for a finished saga ignored", slog.String("outcome", string(ev.Outcome)),
			slog.String("state", string(st.saga.State)))
	}
	return nil
}

// onTimeout acts when the current step got no answer in time. known is payment's answer to a
// direct question (nil if it had no payment or could not be asked).
func (st *step) onTimeout(known *PaymentResult) error {
	if !st.saga.IsDue(st.now) {
		return nil // answered meanwhile
	}
	cfg := st.svc.cfg
	switch st.saga.State {
	case domain.SagaAwaitingPayment:
		if known != nil {
			switch known.Status {
			case PaymentSucceeded:
				st.log.InfoContext(st.ctx, "saga: payment succeeded but its event is late; completing")
				return st.complete(known.PaymentID)
			case PaymentFailed:
				return st.abort(known.FailureReason)
			case PaymentPending, PaymentRefunded:
			}
		}
		if st.saga.Attempts < cfg.MaxAttempts {
			st.log.WarnContext(st.ctx, "saga: no payment answer in time; sending the charge again",
				slog.Int("attempt", st.saga.Attempts+1), slog.Int("max_attempts", cfg.MaxAttempts))
			if err := st.saga.Retry(st.now.Add(cfg.StepTimeout), st.now); err != nil {
				return err
			}
			return st.repos.PaymentCommands.RequestCharge(st.ctx, st.order)
		}
		st.log.WarnContext(st.ctx, "saga: payment did not answer; giving up and compensating")
		return st.compensate(domain.FailurePaymentTimeout)

	case domain.SagaCompensating:
		if err := st.saga.Retry(st.now.Add(cfg.compensationRetryAfter(st.saga.Attempts+1)), st.now); err != nil {
			return err
		}
		lvl := slog.LevelWarn
		if st.saga.Attempts > cfg.MaxAttempts {
			lvl = slog.LevelError // still retrying, but somebody should look at it
		}
		st.log.Log(st.ctx, lvl, "saga: refund not confirmed yet; sending it again", slog.Int("attempt", st.saga.Attempts))
		return st.repos.PaymentCommands.RequestRefund(st.ctx, st.order, st.saga.FailureReason)

	case domain.SagaCompleted, domain.SagaAborted, domain.SagaCompensated:
	}
	return nil
}

// complete confirms the order and sells its seats — or, if the seats are gone (the hold lapsed
// while the worker was down), compensates with a refund.
func (st *step) complete(paymentID string) error {
	n, err := st.repos.Seats.ExtendOrderHold(st.ctx, st.order.ID, st.order.ExpiresAt) // locks + counts our seats
	if err != nil {
		return err
	}
	if n != len(st.order.Items) {
		st.log.WarnContext(st.ctx, "saga: paid but the order no longer holds its seats; refunding",
			slog.Int("held", n), slog.Int("items", len(st.order.Items)))
		return st.compensate(domain.FailureSeatsLost)
	}
	if _, err := st.repos.Seats.SellOrderSeats(st.ctx, st.order.ID); err != nil {
		return err
	}
	if err := st.order.CompleteConfirmation(st.now); err != nil {
		return err
	}
	return st.saga.Complete(paymentID, st.now)
}

// abort fails the order after a declined payment: release the seats, nothing to refund.
func (st *step) abort(reason string) error {
	if reason == "" {
		reason = "unknown"
	}
	if err := st.order.FailConfirmation(domain.FailurePaymentDeclined+":"+reason, st.now); err != nil {
		return err
	}
	if _, err := st.repos.Seats.ReleaseOrderSeats(st.ctx, st.order.ID); err != nil {
		return err
	}
	return st.saga.Abort(reason, st.now)
}

// compensate fails the order, releases its seats and asks payment to give the money back
// (or to make sure it is never taken).
func (st *step) compensate(reason string) error {
	if err := st.order.FailConfirmation(reason, st.now); err != nil {
		return err
	}
	if _, err := st.repos.Seats.ReleaseOrderSeats(st.ctx, st.order.ID); err != nil {
		return err
	}
	if err := st.saga.Compensate(reason, st.now.Add(st.svc.cfg.StepTimeout), st.now); err != nil {
		return err
	}
	if err := st.repos.PaymentCommands.RequestRefund(st.ctx, st.order, reason); err != nil {
		return fmt.Errorf("request refund: %w", err)
	}
	return nil
}
