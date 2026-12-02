package svcauth_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/svcauth"
)

var secret = []byte(strings.Repeat("s", svcauth.MinSecretLength))

func newPair(t *testing.T, clk *clock.Manual, service, audience string, allowed ...string) (*svcauth.Signer, *svcauth.Verifier) {
	t.Helper()
	s, err := svcauth.NewSigner(svcauth.SignerConfig{Secret: secret, Service: service, Audience: audience, TTL: time.Minute, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	v, err := svcauth.NewVerifier(svcauth.VerifierConfig{Secret: secret, Audience: "payment", AllowedCallers: allowed, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	return s, v
}

func bearer(t *testing.T, s *svcauth.Signer) string {
	t.Helper()
	md, err := s.GetRequestMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return md["authorization"]
}

func TestSignerVerifier(t *testing.T) {
	clk := clock.NewManual(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))

	t.Run("valid caller", func(t *testing.T) {
		s, v := newPair(t, clk, "booking", "payment", "booking")
		caller, err := v.Verify(bearer(t, s))
		if err != nil || caller != "booking" {
			t.Fatalf("Verify = %q, %v", caller, err)
		}
	})

	t.Run("caller not in allowlist", func(t *testing.T) {
		s, v := newPair(t, clk, "realtime", "payment", "booking")
		if _, err := v.Verify(bearer(t, s)); !errors.Is(err, svcauth.ErrForbidden) {
			t.Fatalf("err = %v, want ErrForbidden", err)
		}
	})

	t.Run("wrong audience", func(t *testing.T) {
		s, v := newPair(t, clk, "booking", "booking", "booking")
		if _, err := v.Verify(bearer(t, s)); !errors.Is(err, svcauth.ErrUnauthenticated) {
			t.Fatalf("err = %v, want ErrUnauthenticated", err)
		}
	})

	t.Run("wrong secret", func(t *testing.T) {
		s, err := svcauth.NewSigner(svcauth.SignerConfig{
			Secret: []byte(strings.Repeat("x", 32)), Service: "booking", Audience: "payment", TTL: time.Minute, Now: clk.Now,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, v := newPair(t, clk, "booking", "payment", "booking")
		if _, err := v.Verify(bearer(t, s)); !errors.Is(err, svcauth.ErrUnauthenticated) {
			t.Fatalf("err = %v, want ErrUnauthenticated", err)
		}
	})

	t.Run("missing or malformed header", func(t *testing.T) {
		_, v := newPair(t, clk, "booking", "payment", "booking")
		for _, h := range []string{"", "Bearer ", "Basic abc", "Bearer not-a-jwt"} {
			if _, err := v.Verify(h); !errors.Is(err, svcauth.ErrUnauthenticated) {
				t.Errorf("Verify(%q) = %v, want ErrUnauthenticated", h, err)
			}
		}
	})

	t.Run("expired token", func(t *testing.T) {
		clk := clock.NewManual(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
		s, v := newPair(t, clk, "booking", "payment", "booking")
		token := bearer(t, s)
		clk.Advance(2 * time.Minute)
		if _, err := v.Verify(token); !errors.Is(err, svcauth.ErrUnauthenticated) {
			t.Fatalf("err = %v, want ErrUnauthenticated", err)
		}
	})
}

func TestSignerCachesAndRenews(t *testing.T) {
	clk := clock.NewManual(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	s, v := newPair(t, clk, "booking", "payment", "booking")

	first := bearer(t, s)
	clk.Advance(30 * time.Second)
	if got := bearer(t, s); got != first {
		t.Fatal("token renewed before 80% of its lifetime")
	}
	clk.Advance(20 * time.Second) // 50s of 60s used
	renewed := bearer(t, s)
	if renewed == first {
		t.Fatal("token not renewed after 80% of its lifetime")
	}
	if _, err := v.Verify(renewed); err != nil {
		t.Fatalf("renewed token invalid: %v", err)
	}
}

func TestConfigValidation(t *testing.T) {
	if _, err := svcauth.NewSigner(svcauth.SignerConfig{Secret: []byte("short"), Service: "a", Audience: "b", TTL: time.Minute}); err == nil {
		t.Error("short secret accepted by signer")
	}
	if _, err := svcauth.NewVerifier(svcauth.VerifierConfig{Secret: secret, Audience: "payment"}); err == nil {
		t.Error("verifier without allowed callers accepted")
	}
}
