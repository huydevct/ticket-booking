package authn

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// AdmissionAudience is the audience of admission tokens. It differs from the access-token audience,
// so neither kind of token is accepted in place of the other although both share the signing key.
const AdmissionAudience = "booking-admission"

// Admission issues and verifies waiting-room admission tokens (ADR-0014): an HS256 JWT saying
// "user U may order seats of event E until T". Verifying it needs no storage, so PlaceOrder does not
// touch the queue on its hot path.
type Admission struct {
	secret []byte
	issuer string
	ttl    time.Duration
}

// NewAdmission returns an admission token issuer/verifier.
func NewAdmission(secret []byte, issuer string, ttl time.Duration) *Admission {
	return &Admission{secret: secret, issuer: issuer, ttl: ttl}
}

type admissionClaims struct {
	EventID string `json:"event_id"`
	jwt.RegisteredClaims
}

// Issue implements app.AdmissionTokens.
func (a *Admission) Issue(eventID, userID uuid.UUID, now time.Time) (string, time.Time, error) {
	exp := now.Add(a.ttl)
	c := admissionClaims{
		EventID: eventID.String(),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    a.issuer,
			Subject:   userID.String(),
			Audience:  jwt.ClaimStrings{AdmissionAudience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
		},
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(a.secret)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign admission token: %w", err)
	}
	return token, exp, nil
}

// Verify implements app.AdmissionTokens. Every failure is a domain forbidden error.
func (a *Admission) Verify(token string, eventID, userID uuid.UUID, now time.Time) error {
	var c admissionClaims
	_, err := jwt.ParseWithClaims(token, &c,
		func(*jwt.Token) (any, error) { return a.secret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(a.issuer),
		jwt.WithAudience(AdmissionAudience),
		jwt.WithSubject(userID.String()),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(func() time.Time { return now }),
	)
	switch {
	case errors.Is(err, jwt.ErrTokenExpired):
		return domain.Forbidden("admission token expired; ask the queue for a new one")
	case err != nil:
		return domain.Forbidden("invalid admission token")
	case c.EventID != eventID.String():
		return domain.Forbidden("admission token is for another event")
	}
	return nil
}
