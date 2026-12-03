package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// TokenPair is returned on login and refresh.
type TokenPair struct {
	AccessToken      string
	AccessExpiresAt  time.Time
	RefreshToken     string
	RefreshExpiresAt time.Time
}

// AuthService handles registration, login and the refresh token lifecycle.
//
// Refresh tokens are opaque random strings; only their SHA-256 is stored.
// Every refresh rotates the token. Presenting an already-rotated token means it
// was stolen or replayed, so the whole token family (session) is revoked.
type AuthService struct {
	repos      Repositories
	uow        UnitOfWork
	hasher     PasswordHasher
	tokens     AccessTokenIssuer
	clock      Clock
	refreshTTL time.Duration
	logger     *slog.Logger
	dummyHash  string
}

// NewAuthService builds an AuthService.
func NewAuthService(repos Repositories, uow UnitOfWork, hasher PasswordHasher, tokens AccessTokenIssuer,
	clk Clock, refreshTTL time.Duration, logger *slog.Logger,
) (*AuthService, error) {
	// Hash of a random password, verified against when the email does not exist,
	// so "unknown email" and "wrong password" take the same time (no user enumeration).
	dummy, err := hasher.Hash(context.Background(), rand.Text())
	if err != nil {
		return nil, fmt.Errorf("compute dummy hash: %w", err)
	}
	return &AuthService{
		repos: repos, uow: uow, hasher: hasher, tokens: tokens, clock: clk,
		refreshTTL: refreshTTL, logger: logger, dummyHash: dummy,
	}, nil
}

var errInvalidCredentials = domain.Unauthenticated("invalid email or password")

// Register creates a regular user account.
func (s *AuthService) Register(ctx context.Context, email, password string) (domain.User, error) {
	email, err := domain.NormalizeEmail(email)
	if err != nil {
		return domain.User{}, err
	}
	if err := domain.ValidatePassword(password); err != nil {
		return domain.User{}, err
	}
	hash, err := s.hasher.Hash(ctx, password)
	if err != nil {
		return domain.User{}, fmt.Errorf("hash password: %w", err)
	}
	u := domain.NewUser(newID(), email, hash, s.clock.Now())
	if err := s.repos.Users.Create(ctx, u); err != nil {
		return domain.User{}, err
	}
	return u, nil
}

// Login verifies credentials and starts a new session (token family).
func (s *AuthService) Login(ctx context.Context, email, password string) (TokenPair, error) {
	email, err := domain.NormalizeEmail(email)
	if err != nil {
		return TokenPair{}, errInvalidCredentials
	}

	u, err := s.repos.Users.GetByEmail(ctx, email)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		if _, err := s.hasher.Verify(ctx, password, s.dummyHash); err != nil {
			return TokenPair{}, err // saturated: same answer as for an existing email
		}
		return TokenPair{}, errInvalidCredentials
	case err != nil:
		return TokenPair{}, err
	}

	ok, err := s.hasher.Verify(ctx, password, u.PasswordHash)
	if err != nil {
		return TokenPair{}, fmt.Errorf("verify password: %w", err)
	}
	if !ok {
		return TokenPair{}, errInvalidCredentials
	}

	now := s.clock.Now()
	plain, rt := s.newRefreshToken(u.ID, newID(), now)
	if err := s.repos.RefreshTokens.Create(ctx, rt); err != nil {
		return TokenPair{}, err
	}
	return s.pair(u, plain, rt, now)
}

// Refresh rotates a refresh token and returns a new token pair.
func (s *AuthService) Refresh(ctx context.Context, refreshToken string) (TokenPair, error) {
	now := s.clock.Now()
	var (
		pair          TokenPair
		reuseDetected bool
		familyID      uuid.UUID
	)

	err := s.uow.Do(ctx, func(ctx context.Context, repos Repositories) error {
		old, err := repos.RefreshTokens.GetByHashForUpdate(ctx, hashRefreshToken(refreshToken))
		if errors.Is(err, domain.ErrNotFound) {
			return domain.Unauthenticated("invalid refresh token")
		}
		if err != nil {
			return err
		}

		if old.IsRevoked() {
			// Reuse of a rotated token: revoke the whole family, and COMMIT that revocation
			// (return nil) before reporting the failure to the caller.
			reuseDetected, familyID = true, old.FamilyID
			return repos.RefreshTokens.RevokeFamily(ctx, old.FamilyID, now)
		}
		if old.IsExpired(now) {
			return domain.Unauthenticated("refresh token expired")
		}

		u, err := repos.Users.GetByID(ctx, old.UserID)
		if err != nil {
			return err
		}
		plain, next := s.newRefreshToken(u.ID, old.FamilyID, now)
		if err := repos.RefreshTokens.Create(ctx, next); err != nil {
			return err
		}
		if err := repos.RefreshTokens.MarkReplaced(ctx, old.ID, next.ID, now); err != nil {
			return err
		}
		pair, err = s.pair(u, plain, next, now)
		return err
	})
	if err != nil {
		return TokenPair{}, err
	}
	if reuseDetected {
		s.logger.WarnContext(ctx, "refresh token reuse detected, session revoked", slog.String("family_id", familyID.String()))
		return TokenPair{}, domain.Unauthenticated("invalid refresh token")
	}
	return pair, nil
}

// Logout revokes the session the refresh token belongs to. Unknown tokens are ignored (idempotent).
func (s *AuthService) Logout(ctx context.Context, refreshToken string) error {
	t, err := s.repos.RefreshTokens.GetByHash(ctx, hashRefreshToken(refreshToken))
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.repos.RefreshTokens.RevokeFamily(ctx, t.FamilyID, s.clock.Now())
}

// Me returns the authenticated user's account.
func (s *AuthService) Me(ctx context.Context, p Principal) (domain.User, error) {
	if !p.IsAuthenticated() {
		return domain.User{}, domain.Unauthenticated("authentication required")
	}
	return s.repos.Users.GetByID(ctx, p.UserID)
}

func (s *AuthService) newRefreshToken(userID, familyID uuid.UUID, now time.Time) (string, domain.RefreshToken) {
	plain := randomToken()
	return plain, domain.RefreshToken{
		ID:        newID(),
		UserID:    userID,
		FamilyID:  familyID,
		TokenHash: hashRefreshToken(plain),
		ExpiresAt: now.Add(s.refreshTTL),
		CreatedAt: now,
	}
}

func (s *AuthService) pair(u domain.User, plainRefresh string, rt domain.RefreshToken, now time.Time) (TokenPair, error) {
	access, exp, err := s.tokens.Issue(u, now)
	if err != nil {
		return TokenPair{}, fmt.Errorf("issue access token: %w", err)
	}
	return TokenPair{AccessToken: access, AccessExpiresAt: exp, RefreshToken: plainRefresh, RefreshExpiresAt: rt.ExpiresAt}, nil
}

// randomToken returns 256 bits of randomness, base64url-encoded.
func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error (Go 1.24+)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashRefreshToken(plain string) []byte {
	sum := sha256.Sum256([]byte(plain))
	return sum[:]
}
