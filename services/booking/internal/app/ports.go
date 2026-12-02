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

// PaymentStatus is the outcome of a charge as reported by the payment service.
type PaymentStatus string

// Payment statuses.
const (
	PaymentPending   PaymentStatus = "pending"
	PaymentSucceeded PaymentStatus = "succeeded"
	PaymentFailed    PaymentStatus = "failed"
	PaymentRefunded  PaymentStatus = "refunded"
)

// ChargeRequest asks the payment service to charge a customer for an order.
type ChargeRequest struct {
	OrderID    uuid.UUID
	CustomerID uuid.UUID
	Amount     int64 // minor units
	Currency   string
}

// PaymentResult is the outcome of a charge.
type PaymentResult struct {
	PaymentID     string
	Status        PaymentStatus
	FailureReason string // set when failed, e.g. "insufficient_funds"
}

// PaymentGateway is the payment service as seen by booking. Both calls are idempotent per order.
type PaymentGateway interface {
	// Charge charges the customer once per order. A declined charge is a result (status failed),
	// not an error. ErrPaymentUnavailable means the outcome is not known yet.
	Charge(ctx context.Context, req ChargeRequest) (PaymentResult, error)
	// Refund returns the money of a succeeded charge.
	Refund(ctx context.Context, orderID uuid.UUID) (PaymentResult, error)
}

// ErrPaymentUnavailable means the payment service (or the bank behind it) could not complete the
// call in time; the charge may or may not have happened, and repeating it is safe.
var ErrPaymentUnavailable = errors.New("payment unavailable")

// Repositories groups every repository, bound either to the connection pool or to one transaction.
type Repositories struct {
	Users         UserRepository
	RefreshTokens RefreshTokenRepository
	Venues        VenueRepository
	Events        EventRepository
	Seats         SeatRepository
	Orders        OrderRepository
}

// UnitOfWork runs fn inside a single database transaction.
// The transaction commits when fn returns nil and rolls back otherwise.
type UnitOfWork interface {
	Do(ctx context.Context, fn func(ctx context.Context, repos Repositories) error) error
}

// PasswordHasher hashes and verifies passwords.
type PasswordHasher interface {
	Hash(password string) (string, error)
	Verify(password, encodedHash string) (bool, error)
}

// AccessTokenIssuer issues short-lived access tokens.
type AccessTokenIssuer interface {
	Issue(u domain.User, now time.Time) (token string, expiresAt time.Time, err error)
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
