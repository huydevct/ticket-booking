// Package app contains the use cases of the booking service.
//
// It orchestrates domain objects and talks to the outside world only through
// the interfaces (ports) declared in this file; adapters implement them.
package app

import (
	"context"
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
}

// Repositories groups every repository, bound either to the connection pool or to one transaction.
type Repositories struct {
	Users         UserRepository
	RefreshTokens RefreshTokenRepository
	Venues        VenueRepository
	Events        EventRepository
	Seats         SeatRepository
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
