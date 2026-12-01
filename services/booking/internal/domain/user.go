package domain

import (
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Role is a user's authorization role.
type Role string

// Roles.
const (
	RoleUser  Role = "user"
	RoleAdmin Role = "admin"
)

// Password length limits. The upper bound protects the (deliberately slow) hash function from abuse.
const (
	MinPasswordLength = 8
	MaxPasswordLength = 128
	maxEmailLength    = 254
)

// User is a registered account.
type User struct {
	ID           uuid.UUID
	Email        string
	PasswordHash string
	Role         Role
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// NewUser creates a regular user. email must already be normalized.
func NewUser(id uuid.UUID, email, passwordHash string, now time.Time) User {
	return User{ID: id, Email: email, PasswordHash: passwordHash, Role: RoleUser, CreatedAt: now, UpdatedAt: now}
}

// IsAdmin reports whether the user has the admin role.
func (r Role) IsAdmin() bool { return r == RoleAdmin }

// NormalizeEmail trims and lower-cases an address and checks it is a bare address
// (no display name such as "Bob <bob@x.com>").
func NormalizeEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" {
		return "", Invalid("email", "is required")
	}
	if len(email) > maxEmailLength {
		return "", Invalid("email", "must be at most 254 characters")
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || !strings.Contains(email[strings.LastIndex(email, "@")+1:], ".") {
		return "", Invalid("email", "must be a valid email address")
	}
	return email, nil
}

// ValidatePassword enforces the password policy (length only, following NIST SP 800-63B).
func ValidatePassword(password string) error {
	n := utf8.RuneCountInString(password)
	switch {
	case n < MinPasswordLength:
		return Invalid("password", "must be at least 8 characters")
	case n > MaxPasswordLength:
		return Invalid("password", "must be at most 128 characters")
	}
	return nil
}

// RefreshToken is a stored, hashed refresh token belonging to a token family (one login session).
type RefreshToken struct {
	ID         uuid.UUID
	UserID     uuid.UUID
	FamilyID   uuid.UUID
	TokenHash  []byte
	ExpiresAt  time.Time
	RevokedAt  *time.Time
	ReplacedBy *uuid.UUID
	CreatedAt  time.Time
}

// IsRevoked reports whether the token was revoked or already rotated.
func (t RefreshToken) IsRevoked() bool { return t.RevokedAt != nil }

// IsExpired reports whether the token is past its expiry at now.
func (t RefreshToken) IsExpired(now time.Time) bool { return !now.Before(t.ExpiresAt) }
