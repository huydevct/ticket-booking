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
	repos  Repositories
	uow    UnitOfWork
	holder SeatHolder
	locker SeatLocker // only for the redis strategy; nil otherwise
	admit  AdmissionTokens
	clock  Clock
	ttl    time.Duration
	saga   SagaConfig
	logger *slog.Logger
}

// OrderServiceConfig configures an OrderService.
type OrderServiceConfig struct {
	Holder SeatHolder
	Locker SeatLocker // required when Holder is RedisHolder
	// Admission checks the token required to order seats of an event with a waiting room.
	Admission AdmissionTokens
	HoldTTL   time.Duration
	Saga      SagaConfig
}

// NewOrderService builds an OrderService.
func NewOrderService(repos Repositories, uow UnitOfWork, clk Clock, logger *slog.Logger, cfg OrderServiceConfig) (*OrderService, error) {
	if cfg.Holder == nil {
		return nil, errors.New("order service: a seat holder is required")
	}
	if cfg.Holder.Name() == StrategyRedis && cfg.Locker == nil {
		return nil, errors.New("order service: the redis strategy requires a seat locker")
	}
	if err := cfg.Saga.validate(); err != nil {
		return nil, fmt.Errorf("order service: %w", err)
	}
	return &OrderService{
		repos: repos, uow: uow, holder: cfg.Holder, locker: cfg.Locker, admit: cfg.Admission,
		clock: clk, ttl: cfg.HoldTTL, saga: cfg.Saga, logger: logger,
	}, nil
}

// HolderName returns the active hold strategy.
func (s *OrderService) HolderName() string { return s.holder.Name() }

// PlaceOrderInput is a request to hold seats.
type PlaceOrderInput struct {
	EventID        uuid.UUID
	SeatIDs        []uuid.UUID
	IdempotencyKey string
	// AdmissionToken is required for events with a waiting room (see QueueService).
	AdmissionToken string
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
	if event.WaitingRoom {
		if err := s.checkAdmission(event.ID, p.UserID, in.AdmissionToken, now); err != nil {
			return domain.Order{}, false, err
		}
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

// ConfirmOrder starts paying for a pending order and returns at once with the order "confirming":
// the payment runs asynchronously as a saga (see SagaService). The client polls the order until
// it is "confirmed" or "failed".
//
// In ONE transaction it moves the order to confirming, extends the seat hold for the whole saga,
// creates the saga and writes the ChargeRequested command to the outbox. Either all of it happens
// or none — there is no state in which the order waits for a payment nobody asked for.
//
// Repeating the call is safe: a confirming or confirmed order is returned unchanged.
func (s *OrderService) ConfirmOrder(ctx context.Context, p Principal, id uuid.UUID) (domain.Order, error) {
	return s.mutate(ctx, p, id, func(ctx context.Context, repos Repositories, o *domain.Order, now time.Time) error {
		if o.Status == domain.OrderConfirming || o.Status == domain.OrderConfirmed {
			return nil
		}
		if err := o.StartConfirmation(now.Add(s.saga.holdFor()), now); err != nil {
			return err
		}
		n, err := repos.Seats.ExtendOrderHold(ctx, o.ID, o.ExpiresAt)
		if err != nil {
			return err
		}
		if n != len(o.Items) {
			return domain.Conflict("the order no longer holds all of its seats")
		}
		if err := repos.Sagas.Create(ctx, domain.NewSaga(o.ID, now.Add(s.saga.StepTimeout), now)); err != nil {
			return err
		}
		return repos.PaymentCommands.RequestCharge(ctx, *o)
	})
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

// checkAdmission lets a buyer of a waiting-room event through only with a valid admission token.
// The check is stateless (a signed token), so the order hot path does not touch the queue.
func (s *OrderService) checkAdmission(eventID, userID uuid.UUID, token string, now time.Time) error {
	if s.admit == nil {
		return domain.Unavailable("this event sells through a waiting room, which is not available")
	}
	if token == "" {
		return domain.Forbidden("this event sells through a waiting room: join the queue (POST /v1/events/" +
			eventID.String() + "/queue) and send the admission token in the Admission-Token header")
	}
	return s.admit.Verify(token, eventID, userID, now)
}
