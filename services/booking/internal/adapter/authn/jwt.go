package authn

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// JWTConfig configures access tokens.
type JWTConfig struct {
	Secret   []byte // HMAC key, at least 32 bytes
	Issuer   string
	Audience string
	TTL      time.Duration
}

// JWT issues and verifies HS256 access tokens.
type JWT struct {
	cfg JWTConfig
	now func() time.Time
}

// NewJWT returns a JWT issuer/verifier. now is used when verifying expiry.
func NewJWT(cfg JWTConfig, now func() time.Time) *JWT { return &JWT{cfg: cfg, now: now} }

type claims struct {
	Role string `json:"role"`
	jwt.RegisteredClaims
}

// Issue implements app.AccessTokenIssuer.
func (j *JWT) Issue(u domain.User, now time.Time) (string, time.Time, error) {
	exp := now.Add(j.cfg.TTL)
	c := claims{
		Role: string(u.Role),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    j.cfg.Issuer,
			Subject:   u.ID.String(),
			Audience:  jwt.ClaimStrings{j.cfg.Audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
			ID:        uuid.NewString(),
		},
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(j.cfg.Secret)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign token: %w", err)
	}
	return token, exp, nil
}

// Verify parses and validates an access token and returns the caller it represents.
// Every failure is reported as a domain unauthenticated error.
func (j *JWT) Verify(token string) (app.Principal, error) {
	var c claims
	_, err := jwt.ParseWithClaims(token, &c,
		func(*jwt.Token) (any, error) { return j.cfg.Secret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), // reject "none" and algorithm confusion
		jwt.WithIssuer(j.cfg.Issuer),
		jwt.WithAudience(j.cfg.Audience),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(j.now),
	)
	if err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return app.Principal{}, domain.Unauthenticated("access token expired")
		}
		return app.Principal{}, domain.Unauthenticated("invalid access token")
	}
	id, err := uuid.Parse(c.Subject)
	if err != nil {
		return app.Principal{}, domain.Unauthenticated("invalid access token")
	}
	return app.Principal{UserID: id, Role: domain.Role(c.Role)}, nil
}
