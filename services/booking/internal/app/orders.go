package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// OrderService places, confirms and cancels orders. Placing an order holds its seats.
type OrderService struct {
	repos    Repositories
	uow      UnitOfWork
	holder   SeatHolder
	locker   SeatLocker // only for the redis strategy; nil otherwise
	payments PaymentGateway
	clock    Clock
	ttl      time.Duration
	minLeft  time.Duration
	logger   *slog.Logger
}

// OrderServiceConfig configures an OrderService.
type OrderServiceConfig struct {
	Holder   SeatHolder
	Locker   SeatLocker // required when Holder is RedisHolder
	Payments PaymentGateway
	HoldTTL  time.Duration
	// MinHoldLeft refuses to start a payment when the hold expires sooner than this, so the
	// payment cannot outlive the hold (which would force a refund).
	MinHoldLeft time.Duration
}

// NewOrderService builds an OrderService.
func NewOrderService(repos Repositories, uow UnitOfWork, clk Clock, logger *slog.Logger, cfg OrderServiceConfig) (*OrderService, error) {
	if cfg.Holder == nil {
		return nil, errors.New("order service: a seat holder is required")
	}
	if cfg.Holder.Name() == StrategyRedis && cfg.Locker == nil {
		return nil, errors.New("order service: the redis strategy requires a seat locker")
	}
	if cfg.Payments == nil {
		return nil, errors.New("order service: a payment gateway is required")
	}
	return &OrderService{
		repos: repos, uow: uow, holder: cfg.Holder, locker: cfg.Locker, payments: cfg.Payments,
		clock: clk, ttl: cfg.HoldTTL, minLeft: cfg.MinHoldLeft, logger: logger,
	}, nil
}

// HolderName returns the active hold strategy.
func (s *OrderService) HolderName() string { return s.holder.Name() }

// PlaceOrderInput is a request to hold seats.
type PlaceOrderInput struct {
	EventID        uuid.UUID
	SeatIDs        []uuid.UUID
	IdempotencyKey string
}

const maxIdempotencyKeyLength = 255

// PlaceOrder creates a pending order holding the requested seats until it expires.
//
// It is idempotent per (user, idempotency key): repeating a request returns the order created the
// first time (replayed = true). Reusing a key with a different request is rejected.
func (s *OrderService) PlaceOrder(ctx context.Context, p Principal, in PlaceOrderInput) (o domain.Order, replayed bool, err error) {
	if !p.IsAuthenticated() {
		return domain.Order{}, false, domain.Unauthenticated("authentication required")
	}
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > maxIdempotencyKeyLength {
		return domain.Order{}, false, domain.Invalid("Idempotency-Key", "header is required and must be at most 255 characters")
	}

	// Fast path for retries, before anything else: a replay must succeed even if the event
	// has stopped selling since the first attempt.
	hash := requestHash(in.EventID, sortedIDs(in.SeatIDs))
	if prev, ok, err := s.replay(ctx, p.UserID, in.IdempotencyKey, hash); ok || err != nil {
		return prev, ok, err
	}

	now := s.clock.Now()
	event, err := s.repos.Events.Get(ctx, in.EventID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && !event.IsPublic()) {
		return domain.Order{}, false, domain.Invalid("event_id", "event does not exist")
	}
	if err != nil {
		return domain.Order{}, false, err
	}
	order, err := domain.NewOrder(newID(), p.UserID, &event, in.SeatIDs, s.ttl, now)
	if err != nil {
		return domain.Order{}, false, err
	}
	order.IdempotencyKey = in.IdempotencyKey
	order.RequestHash = hash

	req := HoldRequest{EventID: order.EventID, OrderID: order.ID, SeatIDs: order.SeatIDs(), HeldUntil: order.ExpiresAt, Now: now}

	if s.locker != nil {
		fence, unlock, err := s.locker.Lock(ctx, req.SeatIDs)
		if errors.Is(err, ErrSeatsLocked) {
			return domain.Order{}, false, domain.Conflict("seats are being booked by someone else; please retry")
		}
		if err != nil {
			return domain.Order{}, false, fmt.Errorf("lock seats: %w", err)
		}
		// Unlock with a fresh context: the request may be cancelled, the locks must still go.
		defer unlock(context.WithoutCancel(ctx))
		req.Fence = fence
	}

	err = s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		// Insert the order first: the unique (user, idempotency key) index makes a concurrent
		// duplicate wait here and then fail, instead of racing us for the seats.
		if err := repos.Orders.Create(ctx, order); err != nil {
			return err
		}
		seats, err := s.holder.Hold(ctx, repos, req)
		if err != nil {
			return err
		}
		if err := order.AttachSeats(seats); err != nil {
			return err
		}
		if err := repos.Orders.CreateItems(ctx, order); err != nil {
			return err
		}
		return repos.Orders.Update(ctx, order)
	})
	if errors.Is(err, ErrIdempotencyKeyUsed) {
		prev, ok, rerr := s.replay(ctx, p.UserID, order.IdempotencyKey, order.RequestHash)
		if rerr != nil || ok {
			return prev, ok, rerr
		}
		return domain.Order{}, false, fmt.Errorf("idempotency key reported as used but no order found: %w", err)
	}
	if err != nil {
		return domain.Order{}, false, err
	}
	return order, false, nil
}

// replay returns the order previously created with the same idempotency key, if any.
func (s *OrderService) replay(ctx context.Context, userID uuid.UUID, key string, hash []byte) (domain.Order, bool, error) {
	prev, err := s.repos.Orders.GetByIdempotencyKey(ctx, userID, key)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Order{}, false, nil
	}
	if err != nil {
		return domain.Order{}, false, err
	}
	if subtle.ConstantTimeCompare(prev.RequestHash, hash) != 1 {
		return domain.Order{}, false, domain.Unprocessable("Idempotency-Key was already used with a different request")
	}
	return prev, true, nil
}

func sortedIDs(ids []uuid.UUID) []uuid.UUID {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return out
}

// requestHash fingerprints the semantic content of a place-order request.
func requestHash(eventID uuid.UUID, sortedSeatIDs []uuid.UUID) []byte {
	h := sha256.New()
	h.Write(eventID[:])
	for _, id := range sortedSeatIDs {
		h.Write(id[:])
	}
	return h.Sum(nil)
}

// GetOrder returns an order visible to the caller (owner or admin); others get not found.
func (s *OrderService) GetOrder(ctx context.Context, p Principal, id uuid.UUID) (domain.Order, error) {
	if !p.IsAuthenticated() {
		return domain.Order{}, domain.Unauthenticated("authentication required")
	}
	o, err := s.repos.Orders.Get(ctx, id)
	if err != nil {
		return domain.Order{}, err
	}
	if !o.CanBeAccessedBy(p.UserID, p.IsAdmin()) {
		return domain.Order{}, domain.NotFound("order")
	}
	return o, nil
}

// ConfirmOrder pays for a pending order through the payment service, then marks it confirmed and
// its seats sold. It is safe to repeat: the charge is idempotent per order, and confirming a
// confirmed order returns it unchanged.
//
// The payment call happens OUTSIDE any database transaction — holding row locks while waiting for
// another service (and a bank) would block the expiry worker and other requests on the same rows.
// The price is a race: the hold can expire, or the user can cancel, while the charge is in flight.
// That case is compensated by refunding the charge.
func (s *OrderService) ConfirmOrder(ctx context.Context, p Principal, id uuid.UUID) (domain.Order, error) {
	o, err := s.GetOrder(ctx, p, id)
	if err != nil {
		return domain.Order{}, err
	}
	switch o.Status {
	case domain.OrderConfirmed:
		return o, nil
	case domain.OrderPending:
	case domain.OrderCancelled, domain.OrderExpired:
		return domain.Order{}, domain.Conflict(fmt.Sprintf("order is %s; only pending orders can be confirmed", o.Status))
	}
	if left := o.ExpiresAt.Sub(s.clock.Now()); left < s.minLeft {
		if left <= 0 {
			return domain.Order{}, domain.Conflict("order has expired")
		}
		return domain.Order{}, domain.Conflict("the seat hold expires too soon to complete a payment; place a new order")
	}

	res, err := s.payments.Charge(ctx, ChargeRequest{OrderID: o.ID, CustomerID: o.UserID, Amount: o.TotalAmount, Currency: o.Currency})
	if errors.Is(err, ErrPaymentUnavailable) {
		return domain.Order{}, domain.Unavailable("the payment could not be completed right now; it is safe to confirm again")
	}
	if err != nil {
		return domain.Order{}, fmt.Errorf("charge order %s: %w", o.ID, err)
	}
	switch res.Status {
	case PaymentSucceeded:
	case PaymentFailed:
		return domain.Order{}, domain.PaymentRequired("the payment was declined: " + res.FailureReason)
	case PaymentRefunded:
		return domain.Order{}, domain.Conflict("the payment for this order was refunded")
	case PaymentPending:
		return domain.Order{}, domain.Unavailable("the payment is still being processed; it is safe to confirm again")
	}

	confirmed, err := s.mutate(ctx, p, id, func(ctx context.Context, repos Repositories, o *domain.Order, now time.Time) error {
		if err := o.Confirm(now); err != nil {
			return err
		}
		n, err := repos.Seats.SellOrderSeats(ctx, o.ID)
		if err != nil {
			return err
		}
		if n != len(o.Items) {
			return domain.Conflict("the order no longer holds all of its seats")
		}
		return nil
	})
	if errors.Is(err, domain.ErrConflict) && s.cannotBeConfirmed(ctx, id) {
		return domain.Order{}, s.compensate(ctx, o, err)
	}
	return confirmed, err // other errors (e.g. a transient DB conflict): the client retries, the charge replays
}

// cannotBeConfirmed reports whether the order has left the pending state or expired for good.
func (s *OrderService) cannotBeConfirmed(ctx context.Context, id uuid.UUID) bool {
	o, err := s.repos.Orders.Get(ctx, id)
	if err != nil {
		return false
	}
	return o.Status != domain.OrderPending || !s.clock.Now().Before(o.ExpiresAt)
}

// compensate refunds a charge whose order could not be confirmed (expired or cancelled meanwhile).
func (s *OrderService) compensate(ctx context.Context, o domain.Order, cause error) error {
	// The client may be gone, but the refund must still happen.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	s.logger.WarnContext(ctx, "order paid but not confirmable; refunding",
		slog.String("order_id", o.ID.String()), slog.Any("cause", cause))
	if _, err := s.payments.Refund(ctx, o.ID); err != nil {
		// Until Phase 4 (saga + outbox) there is no automatic retry: this needs an operator.
		s.logger.ErrorContext(ctx, "REFUND FAILED: order paid but not confirmed; refund it manually",
			slog.String("order_id", o.ID.String()), slog.Any("error", err))
		return domain.Conflict("the order could not be confirmed after payment; the refund is delayed and will be handled")
	}
	return domain.Conflict("the order could not be confirmed after payment (" + cause.Error() + "); the payment was refunded")
}

// CancelOrder cancels a pending order and releases its seats.
func (s *OrderService) CancelOrder(ctx context.Context, p Principal, id uuid.UUID) (domain.Order, error) {
	return s.mutate(ctx, p, id, func(ctx context.Context, repos Repositories, o *domain.Order, now time.Time) error {
		if err := o.Cancel(now); err != nil {
			return err
		}
		_, err := repos.Seats.ReleaseOrderSeats(ctx, o.ID)
		return err
	})
}

func (s *OrderService) mutate(ctx context.Context, p Principal, id uuid.UUID,
	fn func(ctx context.Context, repos Repositories, o *domain.Order, now time.Time) error,
) (domain.Order, error) {
	if !p.IsAuthenticated() {
		return domain.Order{}, domain.Unauthenticated("authentication required")
	}
	var out domain.Order
	err := s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		o, err := repos.Orders.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if !o.CanBeAccessedBy(p.UserID, p.IsAdmin()) {
			return domain.NotFound("order")
		}
		if err := fn(ctx, repos, &o, s.clock.Now()); err != nil {
			return err
		}
		if err := repos.Orders.Update(ctx, o); err != nil {
			return err
		}
		out = o
		return nil
	})
	return out, err
}

// OrderExpirer expires pending orders whose hold time has passed and releases their seats.
// It is safe to run in several processes at once (SKIP LOCKED).
type OrderExpirer struct {
	uow   UnitOfWork
	clock Clock
}

// NewOrderExpirer builds an OrderExpirer.
func NewOrderExpirer(uow UnitOfWork, clk Clock) *OrderExpirer {
	return &OrderExpirer{uow: uow, clock: clk}
}

// ExpireDue expires up to batch due orders in one transaction and returns how many it expired.
func (e *OrderExpirer) ExpireDue(ctx context.Context, batch int) (int, error) {
	now := e.clock.Now()
	n := 0
	err := e.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		orders, err := repos.Orders.ListDueForUpdate(ctx, now, batch)
		if err != nil {
			return err
		}
		for i := range orders {
			o := &orders[i]
			if err := o.Expire(now); err != nil {
				return err
			}
			// Seats already reclaimed by a newer hold (lazy reclaim) are not touched: the query
			// only releases seats that still point at this order.
			if _, err := repos.Seats.ReleaseOrderSeats(ctx, o.ID); err != nil {
				return err
			}
			if err := repos.Orders.Update(ctx, *o); err != nil {
				return err
			}
		}
		n = len(orders)
		return nil
	})
	return n, err
}
