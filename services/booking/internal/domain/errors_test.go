package domain_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

func TestErrorIs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		err    error
		target error
		want   bool
	}{
		{"same kind matches sentinel", domain.NotFound("event"), domain.ErrNotFound, true},
		{"wrapped error still matches", fmt.Errorf("loading: %w", domain.Conflict("x")), domain.ErrConflict, true},
		{"different kind does not match", domain.NotFound("event"), domain.ErrConflict, false},
		{"validator error is validation", func() error {
			var v domain.Validator
			v.Check(false, "name", "is required")
			return v.Err()
		}(), domain.ErrValidation, true},
		{"plain error does not match", errors.New("boom"), domain.ErrNotFound, false},
		{"non-sentinel target does not match", domain.NotFound("a"), domain.NotFound("a"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := errors.Is(tt.err, tt.target); got != tt.want {
				t.Errorf("errors.Is(%v, %v) = %v, want %v", tt.err, tt.target, got, tt.want)
			}
		})
	}
}

func TestValidator(t *testing.T) {
	t.Parallel()

	var v domain.Validator
	if v.Err() != nil {
		t.Fatal("empty validator must return nil error")
	}
	v.Check(true, "ok", "never recorded")
	v.Check(false, "name", "is required")
	v.Check(false, "email", "is invalid")

	var derr *domain.Error
	if !errors.As(v.Err(), &derr) {
		t.Fatalf("want *domain.Error, got %T", v.Err())
	}
	if len(derr.Fields) != 2 || derr.Fields[0].Field != "name" || derr.Fields[1].Field != "email" {
		t.Errorf("unexpected fields: %+v", derr.Fields)
	}
}
