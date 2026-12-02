package authn_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/authn"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

func TestAdmissionToken(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	a := authn.NewAdmission(secret, "ticket-booking", 10*time.Minute)
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	event, user := uuid.New(), uuid.New()

	token, exp, err := a.Issue(event, user, now)
	if err != nil || !exp.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("Issue: %v %v", exp, err)
	}
	if err := a.Verify(token, event, user, now.Add(time.Minute)); err != nil {
		t.Fatalf("valid token refused: %v", err)
	}

	access := authn.NewJWT(authn.JWTConfig{Secret: secret, Issuer: "ticket-booking", Audience: "ticket-booking-api", TTL: time.Hour},
		func() time.Time { return now })
	accessToken, _, _ := access.Issue(domain.User{ID: user, Role: domain.RoleUser}, now)

	for name, tc := range map[string]struct {
		token       string
		event, user uuid.UUID
		at          time.Time
	}{
		"other event":     {token, uuid.New(), user, now},
		"other user":      {token, event, uuid.New(), now},
		"expired":         {token, event, user, now.Add(11 * time.Minute)},
		"garbage":         {"not-a-token", event, user, now},
		"access token":    {accessToken, event, user, now},
		"other signature": {mustIssue(t, authn.NewAdmission([]byte("another-secret-another-secret-xx"), "ticket-booking", time.Hour), event, user, now), event, user, now},
	} {
		t.Run(name, func(t *testing.T) {
			if err := a.Verify(tc.token, tc.event, tc.user, tc.at); !errors.Is(err, domain.ErrForbidden) {
				t.Errorf("want forbidden, got %v", err)
			}
		})
	}

	// And an admission token is not an access token.
	if _, err := access.Verify(token); err == nil {
		t.Error("an admission token must not authenticate API requests")
	}
}

func mustIssue(t *testing.T, a *authn.Admission, event, user uuid.UUID, now time.Time) string {
	t.Helper()
	token, _, err := a.Issue(event, user, now)
	if err != nil {
		t.Fatal(err)
	}
	return token
}
