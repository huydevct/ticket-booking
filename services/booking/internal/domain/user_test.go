package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

func TestNormalizeEmail(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "Alice@Example.COM", want: "alice@example.com"},
		{in: "  bob@example.com  ", want: "bob@example.com"},
		{in: "a.b+tag@sub.example.vn", want: "a.b+tag@sub.example.vn"},
		{in: "", wantErr: true},
		{in: "not-an-email", wantErr: true},
		{in: "Bob <bob@example.com>", wantErr: true},
		{in: "bob@localhost", wantErr: true},
		{in: strings.Repeat("a", 250) + "@x.com", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, err := domain.NormalizeEmail(tt.in)
			if tt.wantErr {
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("want validation error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidatePassword(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pw      string
		wantErr bool
	}{
		{"too short", "1234567", true},
		{"min length", "12345678", false},
		{"unicode counts runes not bytes", "mậtkhẩu1", false},
		{"max length", strings.Repeat("a", 128), false},
		{"too long", strings.Repeat("a", 129), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := domain.ValidatePassword(tt.pw)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidatePassword() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestRefreshTokenState(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	tok := domain.RefreshToken{ExpiresAt: now.Add(time.Hour)}

	if tok.IsRevoked() {
		t.Error("new token must not be revoked")
	}
	if tok.IsExpired(now) {
		t.Error("token must not be expired before ExpiresAt")
	}
	if !tok.IsExpired(now.Add(time.Hour)) {
		t.Error("token must be expired exactly at ExpiresAt")
	}
	tok.RevokedAt = &now
	if !tok.IsRevoked() {
		t.Error("token with RevokedAt must be revoked")
	}
}
