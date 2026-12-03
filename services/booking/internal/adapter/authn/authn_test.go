package authn_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/authn"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// Cheap parameters keep tests fast; production uses DefaultArgon2idParams.
var testParams = authn.Argon2idParams{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}

func TestArgon2id(t *testing.T) {
	t.Parallel()
	h := authn.NewArgon2id(testParams, authn.Limits{Concurrency: 2, MaxWait: time.Second})

	hash, err := h.Hash(t.Context(), "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=1024,t=1,p=1$") {
		t.Errorf("unexpected encoding: %s", hash)
	}

	other, _ := h.Hash(t.Context(), "correct horse battery staple")
	if other == hash {
		t.Error("two hashes of the same password must differ (random salt)")
	}

	tests := []struct {
		name    string
		pw      string
		hash    string
		want    bool
		wantErr bool
	}{
		{"correct password", "correct horse battery staple", hash, true, false},
		{"wrong password", "Correct horse battery staple", hash, false, false},
		{"hash made with other params still verifies", "pw", mustHash(t, authn.NewArgon2id(authn.Argon2idParams{Memory: 2048, Iterations: 2, Parallelism: 1, SaltLength: 8, KeyLength: 16}, authn.Limits{}), "pw"), true, false},
		{"garbage", "x", "not-a-hash", false, true},
		{"wrong algorithm", "x", "$argon2i$v=19$m=1024,t=1,p=1$c2FsdA$aGFzaA", false, true},
		{"bad base64", "x", "$argon2id$v=19$m=1024,t=1,p=1$!!!$aGFzaA", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := h.Verify(t.Context(), tt.pw, tt.hash)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("Verify = %v, want %v", got, tt.want)
			}
		})
	}
}

func mustHash(t *testing.T, h *authn.Argon2id, pw string) string {
	t.Helper()
	s, err := h.Hash(t.Context(), pw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestJWT(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	cfg := authn.JWTConfig{Secret: []byte(strings.Repeat("s", 32)), Issuer: "iss", Audience: "aud", TTL: 15 * time.Minute}
	user := domain.User{ID: uuid.New(), Role: domain.RoleAdmin}

	issuer := authn.NewJWT(cfg, func() time.Time { return now })
	token, exp, err := issuer.Issue(user, now)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Equal(now.Add(15 * time.Minute)) {
		t.Errorf("exp = %v", exp)
	}

	t.Run("valid token", func(t *testing.T) {
		t.Parallel()
		p, err := issuer.Verify(token)
		if err != nil {
			t.Fatal(err)
		}
		if p.UserID != user.ID || !p.IsAdmin() {
			t.Errorf("principal = %+v", p)
		}
	})

	cases := []struct {
		name     string
		verifier *authn.JWT
		token    string
	}{
		{"expired", authn.NewJWT(cfg, func() time.Time { return now.Add(16 * time.Minute) }), token},
		{"wrong secret", authn.NewJWT(authn.JWTConfig{Secret: []byte(strings.Repeat("x", 32)), Issuer: "iss", Audience: "aud"}, func() time.Time { return now }), token},
		{"wrong audience", authn.NewJWT(authn.JWTConfig{Secret: cfg.Secret, Issuer: "iss", Audience: "other"}, func() time.Time { return now }), token},
		{"wrong issuer", authn.NewJWT(authn.JWTConfig{Secret: cfg.Secret, Issuer: "other", Audience: "aud"}, func() time.Time { return now }), token},
		{"alg none", issuer, noneToken(t, user, now)},
		{"garbage", issuer, "a.b.c"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := tt.verifier.Verify(tt.token); !errors.Is(err, domain.ErrUnauthenticated) {
				t.Errorf("want unauthenticated, got %v", err)
			}
		})
	}
}

func noneToken(t *testing.T, u domain.User, now time.Time) string {
	t.Helper()
	c := jwt.MapClaims{"sub": u.ID.String(), "role": "admin", "iss": "iss", "aud": "aud", "exp": now.Add(time.Hour).Unix()}
	s, err := jwt.NewWithClaims(jwt.SigningMethodNone, c).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
