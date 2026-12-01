package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

const holdTTL = 10 * time.Minute

func onSaleEvent(t *testing.T) (domain.Event, []domain.Seat) {
	t.Helper()
	e := newDraft(t)
	seats, err := domain.NewSeats(e.ID, []domain.SeatRow{{Section: "A", Row: "1", FromNumber: 1, ToNumber: 3, PriceAmount: 100}}, uuid.New, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Publish(len(seats), now); err != nil {
		t.Fatal(err)
	}
	return e, seats
}

func TestNewOrder(t *testing.T) {
	t.Parallel()

	t.Run("computes total and expiry", func(t *testing.T) {
		t.Parallel()
		e, seats := onSaleEvent(t)
		o, err := domain.NewOrder(uuid.New(), uuid.New(), &e, seats[:2], holdTTL, now)
		if err != nil {
			t.Fatalf("NewOrder: %v", err)
		}
		if o.TotalAmount != 200 || o.Currency != "VND" || o.Status != domain.OrderPending || !o.ExpiresAt.Equal(now.Add(holdTTL)) {
			t.Errorf("unexpected order: %+v", o)
		}
	})

	tests := []struct {
		name    string
		build   func(e *domain.Event, seats []domain.Seat) []domain.Seat
		wantErr error
	}{
		{"no seats", func(*domain.Event, []domain.Seat) []domain.Seat { return nil }, domain.ErrValidation},
		{"duplicate seat", func(_ *domain.Event, s []domain.Seat) []domain.Seat { return []domain.Seat{s[0], s[0]} }, domain.ErrValidation},
		{"seat of another event", func(_ *domain.Event, s []domain.Seat) []domain.Seat {
			other := s[0]
			other.EventID = uuid.New()
			return []domain.Seat{other}
		}, domain.ErrValidation},
		{"too many seats", func(_ *domain.Event, s []domain.Seat) []domain.Seat {
			out := make([]domain.Seat, 0, domain.MaxSeatsPerOrder+1)
			for range domain.MaxSeatsPerOrder + 1 {
				seat := s[0]
				seat.ID = uuid.New()
				out = append(out, seat)
			}
			return out
		}, domain.ErrValidation},
		{"event not on sale", func(e *domain.Event, s []domain.Seat) []domain.Seat {
			_ = e.Cancel(now)
			return s
		}, domain.ErrConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e, seats := onSaleEvent(t)
			_, err := domain.NewOrder(uuid.New(), uuid.New(), &e, tt.build(&e, seats), holdTTL, now)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("got %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestOrderTransitions(t *testing.T) {
	t.Parallel()

	newPending := func(t *testing.T) domain.Order {
		t.Helper()
		e, seats := onSaleEvent(t)
		o, err := domain.NewOrder(uuid.New(), uuid.New(), &e, seats[:1], holdTTL, now)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}

	tests := []struct {
		name       string
		act        func(o *domain.Order) error
		wantErr    error
		wantStatus domain.OrderStatus
	}{
		{"confirm before expiry", func(o *domain.Order) error { return o.Confirm(now.Add(time.Minute)) }, nil, domain.OrderConfirmed},
		{"confirm after expiry", func(o *domain.Order) error { return o.Confirm(now.Add(holdTTL)) }, domain.ErrConflict, domain.OrderPending},
		{"cancel pending", func(o *domain.Order) error { return o.Cancel(now) }, nil, domain.OrderCancelled},
		{"expire too early", func(o *domain.Order) error { return o.Expire(now.Add(time.Minute)) }, domain.ErrConflict, domain.OrderPending},
		{"expire after ttl", func(o *domain.Order) error { return o.Expire(now.Add(holdTTL)) }, nil, domain.OrderExpired},
		{"cannot cancel confirmed", func(o *domain.Order) error {
			_ = o.Confirm(now)
			return o.Cancel(now)
		}, domain.ErrConflict, domain.OrderConfirmed},
		{"cannot confirm cancelled", func(o *domain.Order) error {
			_ = o.Cancel(now)
			return o.Confirm(now)
		}, domain.ErrConflict, domain.OrderCancelled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := newPending(t)
			err := tt.act(&o)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("got %v, want %v", err, tt.wantErr)
			}
			if o.Status != tt.wantStatus {
				t.Errorf("status = %s, want %s", o.Status, tt.wantStatus)
			}
		})
	}
}
