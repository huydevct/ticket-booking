// Package app contains the use cases of the booking service.
//
// It orchestrates domain objects and talks to the outside world only through
// the interfaces (ports) declared in this file; adapters implement them.
package app

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// UserRepository persists users.
type UserRepository interface {
	// Create returns a domain conflict error when the email is taken.
	Create(ctx context.Context, u domain.User) error
	GetByEmail(ctx context.Context, email string) (domain.User, error)
	GetByID(ctx context.Context, id uuid.UUID) (domain.User, error)
}

// RefreshTokenRepository persists hashed refresh tokens.
type RefreshTokenRepository interface {
	Create(ctx context.Context, t domain.RefreshToken) error
	GetByHash(ctx context.Context, hash []byte) (domain.RefreshToken, error)
	// GetByHashForUpdate locks the row until the surrounding transaction ends.
	GetByHashForUpdate(ctx context.Context, hash []byte) (domain.RefreshToken, error)
	MarkReplaced(ctx context.Context, id, replacedBy uuid.UUID, at time.Time) error
	RevokeFamily(ctx context.Context, familyID uuid.UUID, at time.Time) error
}

// VenueRepository persists venues.
type VenueRepository interface {
	Create(ctx context.Context, v domain.Venue) error
	Get(ctx context.Context, id uuid.UUID) (domain.Venue, error)
	// List returns up to limit venues with id > after (nil = from the start), ordered by id.
	List(ctx context.Context, after *uuid.UUID, limit int) ([]domain.Venue, error)
}

// EventCursor is a keyset pagination position in the (starts_at, id) ordering.
type EventCursor struct {
	StartsAt time.Time `json:"s"`
	ID       uuid.UUID `json:"i"`
}

// EventFilter selects events for listing.
type EventFilter struct {
	Statuses []domain.EventStatus
	After    *EventCursor
	Limit    int
}

// EventRepository persists events.
type EventRepository interface {
	Create(ctx context.Context, e domain.Event) error
	Get(ctx context.Context, id uuid.UUID) (domain.Event, error)
	// GetForUpdate locks the event row until the surrounding transaction ends.
	GetForUpdate(ctx context.Context, id uuid.UUID) (domain.Event, error)
	Update(ctx context.Context, e domain.Event) error
	List(ctx context.Context, f EventFilter) ([]domain.Event, error)
}

// SeatRepository persists seats.
type SeatRepository interface {
	// CreateMany returns a domain conflict error if any seat position already exists.
	CreateMany(ctx context.Context, seats []domain.Seat) error
	ListByEvent(ctx context.Context, eventID uuid.UUID) ([]domain.Seat, error)
	CountByEvent(ctx context.Context, eventID uuid.UUID) (int, error)

	// HoldConditional atomically holds every seat of req that is holdable and returns the seats it held.
	HoldConditional(ctx context.Context, req HoldRequest) ([]domain.Seat, error)
	// LockForUpdate returns the requested seats of the event, row-locked in ID order.
	LockForUpdate(ctx context.Context, eventID uuid.UUID, seatIDs []uuid.UUID) ([]domain.Seat, error)
	// GetByIDs returns the requested seats of the event without locking.
	GetByIDs(ctx context.Context, eventID uuid.UUID, seatIDs []uuid.UUID) ([]domain.Seat, error)
	// MarkHeld holds the seats for req.OrderID, but only rows whose fence token is lower than req.Fence.
	// It returns the IDs it updated.
	MarkHeld(ctx context.Context, req HoldRequest) ([]uuid.UUID, error)
	// SellOrderSeats marks the seats held by the order as sold and returns how many changed.
	SellOrderSeats(ctx context.Context, orderID uuid.UUID) (int, error)
	// ReleaseOrderSeats makes the seats still held by the order available again and returns how many changed.
	ReleaseOrderSeats(ctx context.Context, orderID uuid.UUID) (int, error)
	// ExtendOrderHold moves held_until of the seats still held by the order and returns how many it changed.
	ExtendOrderHold(ctx context.Context, orderID uuid.UUID, until time.Time) (int, error)
}

// HoldRequest asks to hold seats of one event for one order.
type HoldRequest struct {
	EventID   uuid.UUID
	OrderID   uuid.UUID
	SeatIDs   []uuid.UUID // sorted
	HeldUntil time.Time
	Now       time.Time
	Fence     int64 // fencing token from a distributed lock; 0 when unused
}

// OrderRepository persists orders and their items.
type OrderRepository interface {
	// Create returns ErrIdempotencyKeyUsed when the user already used the order's idempotency key.
	Create(ctx context.Context, o domain.Order) error
	CreateItems(ctx context.Context, o domain.Order) error
	// Get, GetForUpdate and GetByIdempotencyKey return the order with its items.
	Get(ctx context.Context, id uuid.UUID) (domain.Order, error)
	GetForUpdate(ctx context.Context, id uuid.UUID) (domain.Order, error)
	GetByIdempotencyKey(ctx context.Context, userID uuid.UUID, key string) (domain.Order, error)
	Update(ctx context.Context, o domain.Order) error
	// ListDueForUpdate locks up to limit pending orders expired at now, skipping rows locked by others.
	// Items are not loaded.
	ListDueForUpdate(ctx context.Context, now time.Time, limit int) ([]domain.Order, error)
}

// ErrIdempotencyKeyUsed is returned by OrderRepository.Create on a duplicate (user, idempotency key).
var ErrIdempotencyKeyUsed = errors.New("idempotency key already used")

// SeatLocker is a distributed lock over seats (used by the "redis" hold strategy).
type SeatLocker interface {
	// Lock locks all seats or none. It returns a fencing token that grows with every successful lock,
	// and a function that releases the locks. ErrSeatsLocked means another client holds one of them.
	Lock(ctx context.Context, seatIDs []uuid.UUID) (fence int64, unlock func(context.Context), err error)
}

// ErrSeatsLocked is returned by SeatLocker.Lock when a seat is locked by someone else.
var ErrSeatsLocked = errors.New("seats are locked")

// PaymentStatus is the state of an order's payment as reported by the payment service.
type PaymentStatus string

// Payment statuses.
const (
	PaymentPending   PaymentStatus = "pending"
	PaymentSucceeded PaymentStatus = "succeeded"
	PaymentFailed    PaymentStatus = "failed"
	PaymentRefunded  PaymentStatus = "refunded"
)

// PaymentResult is the payment of an order.
type PaymentResult struct {
	PaymentID     string
	Status        PaymentStatus
	FailureReason string // set when failed, e.g. "insufficient_funds"
}

// PaymentStatusReader asks the payment service (gRPC) about the payment of an order. The saga uses
// it when a step times out, to tell "the answer is late" from "nothing happened".
type PaymentStatusReader interface {
	// GetPayment returns a domain not-found error when the order has no payment, and
	// ErrPaymentUnavailable when the payment service cannot answer.
	GetPayment(ctx context.Context, orderID uuid.UUID) (PaymentResult, error)
}

// ErrPaymentUnavailable means the payment service could not answer in time.
var ErrPaymentUnavailable = errors.New("payment unavailable")

// PaymentCommands sends commands to the payment service. Implementations write them to the
// transactional outbox, so they must be bound to the transaction of the state change.
// Both commands are idempotent per order on the payment side.
type PaymentCommands interface {
	RequestCharge(ctx context.Context, o domain.Order) error
	RequestRefund(ctx context.Context, o domain.Order, reason string) error
}

// SagaRepository persists checkout sagas.
type SagaRepository interface {
	Create(ctx context.Context, s domain.Saga) error
	Get(ctx context.Context, orderID uuid.UUID) (domain.Saga, error)
	// GetForUpdate locks the saga row; lock the order row first (same order everywhere: no deadlocks).
	GetForUpdate(ctx context.Context, orderID uuid.UUID) (domain.Saga, error)
	Update(ctx context.Context, s domain.Saga) error
	// ListDue returns up to limit running sagas whose step deadline is <= now, without locking them.
	ListDue(ctx context.Context, now time.Time, limit int) ([]uuid.UUID, error)
}

// Inbox remembers which messages a consumer has handled (bound to the handling transaction).
type Inbox interface {
	// Claim returns false when the message was already handled.
	Claim(ctx context.Context, consumer, messageID string) (bool, error)
}

// Repositories groups every repository, bound either to the connection pool or to one transaction.
type Repositories struct {
	Users         UserRepository
	RefreshTokens RefreshTokenRepository
	Venues        VenueRepository
	Events        EventRepository
	Seats         SeatRepository
	Orders        OrderRepository
	Sagas         SagaRepository
	// PaymentCommands and Inbox are only usable inside UnitOfWork.Do: they must share the transaction.
	PaymentCommands PaymentCommands
	Inbox           Inbox
}

// UnitOfWork runs fn inside a single database transaction.
// The transaction commits when fn returns nil and rolls back otherwise.
type UnitOfWork interface {
	Do(ctx context.Context, fn func(ctx context.Context, repos Repositories) error) error
}

// PasswordHasher hashes and verifies passwords. Both are memory-hard and may wait for a free
// slot: they fail with a domain Unavailable error when the hasher is saturated.
type PasswordHasher interface {
	Hash(ctx context.Context, password string) (string, error)
	Verify(ctx context.Context, password, encodedHash string) (bool, error)
}

// AccessTokenIssuer issues short-lived access tokens.
type AccessTokenIssuer interface {
	Issue(u domain.User, now time.Time) (token string, expiresAt time.Time, err error)
}

// ---- flash sales (ADR-0014) ----

// WaitingRoom is the queue of buyers of an event that sells through a waiting room.
// Users are admitted from the head of the queue at a fixed rate.
type WaitingRoom interface {
	// Enter puts the user at the end of the event's queue, or keeps their place if they are already in it.
	// The queue is forgotten after closesAt.
	Enter(ctx context.Context, eventID, userID uuid.UUID, now, closesAt time.Time) (QueuePlace, error)
	// Place returns the user's place; ok is false if the user is not in the queue.
	Place(ctx context.Context, eventID, userID uuid.UUID, now time.Time) (place QueuePlace, ok bool, err error)
}

// QueuePlace is where a user stands in a waiting room.
type QueuePlace struct {
	Admitted bool
	Ahead    int           // users still waiting in front of this one; 0 when admitted
	Size     int           // users who ever joined the queue
	Wait     time.Duration // estimated time until admission; 0 when admitted
}

// AdmissionTokens issues and checks the tokens that let an admitted user order seats of one event.
type AdmissionTokens interface {
	Issue(eventID, userID uuid.UUID, now time.Time) (token string, expiresAt time.Time, err error)
	// Verify returns a domain error when the token is not valid for this event and user at now.
	Verify(token string, eventID, userID uuid.UUID, now time.Time) error
}

// RateLimiter limits how often one key (e.g. a user) may do something.
type RateLimiter interface {
	Allow(ctx context.Context, key string) (RateDecision, error)
}

// RateDecision is the outcome of one RateLimiter.Allow call.
type RateDecision struct {
	Allowed    bool
	Remaining  int           // requests still allowed right now
	RetryAfter time.Duration // when Allowed is false: how long until the next request may pass
	Limit      int           // burst size
}

// Clock returns the current time.
type Clock interface {
	Now() time.Time
}

// Principal is the authenticated caller. The zero value is an anonymous caller.
type Principal struct {
	UserID uuid.UUID
	Role   domain.Role
}

// IsAuthenticated reports whether the principal represents a logged-in user.
func (p Principal) IsAuthenticated() bool { return p.UserID != uuid.Nil }

// IsAdmin reports whether the principal is an admin.
func (p Principal) IsAdmin() bool { return p.IsAuthenticated() && p.Role.IsAdmin() }

func requireAdmin(p Principal) error {
	if !p.IsAuthenticated() {
		return domain.Unauthenticated("authentication required")
	}
	if !p.IsAdmin() {
		return domain.Forbidden("admin role required")
	}
	return nil
}

// newID returns a time-ordered UUIDv7: good index locality and usable as a pagination key.
func newID() uuid.UUID { return uuid.Must(uuid.NewV7()) }

// Pagination limits.
const (
	DefaultPageSize = 20
	MaxPageSize     = 100
)

func normalizeLimit(n int) int {
	switch {
	case n <= 0:
		return DefaultPageSize
	case n > MaxPageSize:
		return MaxPageSize
	}
	return n
}
