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

func ids(seats ...domain.Seat) []uuid.UUID {
	out := make([]uuid.UUID, len(seats))
	for i, s := range seats {
		out[i] = s.ID
	}
	return out
}

func TestNewOrder(t *testing.T) {
	t.Parallel()

	t.Run("sorted items, priced by AttachSeats", func(t *testing.T) {
		t.Parallel()
		e, seats := onSaleEvent(t)
		o, err := domain.NewOrder(uuid.New(), uuid.New(), &e, ids(seats[2], seats[0]), holdTTL, now)
		if err != nil {
			t.Fatalf("NewOrder: %v", err)
		}
		if o.Status != domain.OrderPending || o.Currency != "VND" || !o.ExpiresAt.Equal(now.Add(holdTTL)) || o.TotalAmount != 0 {
			t.Errorf("unexpected order: %+v", o)
		}
		got := o.SeatIDs()
		if len(got) != 2 || got[0].String() > got[1].String() {
			t.Errorf("seat ids must be sorted, got %v", got)
		}
		if err := o.AttachSeats([]domain.Seat{seats[0], seats[2]}); err != nil {
			t.Fatalf("AttachSeats: %v", err)
		}
		if o.TotalAmount != 200 || o.Items[0].PriceAmount != 100 {
			t.Errorf("unexpected pricing: %+v", o)
		}
	})

	tests := []struct {
		name    string
		build   func(e *domain.Event, seats []domain.Seat) []uuid.UUID
		wantErr error
	}{
		{"no seats", func(*domain.Event, []domain.Seat) []uuid.UUID { return nil }, domain.ErrValidation},
		{"duplicate seat", func(_ *domain.Event, s []domain.Seat) []uuid.UUID { return ids(s[0], s[0]) }, domain.ErrValidation},
		{"nil id", func(*domain.Event, []domain.Seat) []uuid.UUID { return []uuid.UUID{uuid.Nil} }, domain.ErrValidation},
		{"too many seats", func(*domain.Event, []domain.Seat) []uuid.UUID {
			out := make([]uuid.UUID, domain.MaxSeatsPerOrder+1)
			for i := range out {
				out[i] = uuid.New()
			}
			return out
		}, domain.ErrValidation},
		{"event not on sale", func(e *domain.Event, s []domain.Seat) []uuid.UUID {
			_ = e.Cancel(now)
			return ids(s[0])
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

func TestAttachSeatsRejectsMismatch(t *testing.T) {
	t.Parallel()
	e, seats := onSaleEvent(t)

	cases := map[string][]domain.Seat{
		"wrong count":   {seats[0], seats[1]},
		"not selected":  {seats[1]},
		"another event": {func() domain.Seat { s := seats[0]; s.EventID = uuid.New(); return s }()},
	}
	for name, attach := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o, _ := domain.NewOrder(uuid.New(), uuid.New(), &e, ids(seats[0]), holdTTL, now)
			if err := o.AttachSeats(attach); err == nil {
				t.Error("want error")
			}
		})
	}
}

func TestOrderTransitions(t *testing.T) {
	t.Parallel()

	newPending := func(t *testing.T) domain.Order {
		t.Helper()
		e, seats := onSaleEvent(t)
		o, err := domain.NewOrder(uuid.New(), uuid.New(), &e, ids(seats[0]), holdTTL, now)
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
		{"start confirmation before expiry", func(o *domain.Order) error {
			return o.StartConfirmation(now.Add(time.Hour), now.Add(time.Minute))
		}, nil, domain.OrderConfirming},
		{"start confirmation after expiry", func(o *domain.Order) error {
			return o.StartConfirmation(now.Add(time.Hour), now.Add(holdTTL))
		}, domain.ErrConflict, domain.OrderPending},
		{"complete a confirming order", func(o *domain.Order) error {
			_ = o.StartConfirmation(now.Add(time.Hour), now)
			return o.CompleteConfirmation(now)
		}, nil, domain.OrderConfirmed},
		{"cannot complete a pending order", func(o *domain.Order) error { return o.CompleteConfirmation(now) }, domain.ErrConflict, domain.OrderPending},
		{"fail a confirming order", func(o *domain.Order) error {
			_ = o.StartConfirmation(now.Add(time.Hour), now)
			return o.FailConfirmation(domain.FailurePaymentTimeout, now)
		}, nil, domain.OrderFailed},
		{"cannot fail a confirmed order", func(o *domain.Order) error {
			_ = o.StartConfirmation(now.Add(time.Hour), now)
			_ = o.CompleteConfirmation(now)
			return o.FailConfirmation(domain.FailurePaymentTimeout, now)
		}, domain.ErrConflict, domain.OrderConfirmed},
		{"cannot start confirming twice", func(o *domain.Order) error {
			_ = o.StartConfirmation(now.Add(time.Hour), now)
			return o.StartConfirmation(now.Add(time.Hour), now)
		}, domain.ErrConflict, domain.OrderConfirming},
		{"cancel pending", func(o *domain.Order) error { return o.Cancel(now) }, nil, domain.OrderCancelled},
		{"cannot cancel while confirming", func(o *domain.Order) error {
			_ = o.StartConfirmation(now.Add(time.Hour), now)
			return o.Cancel(now)
		}, domain.ErrConflict, domain.OrderConfirming},
		{"expire too early", func(o *domain.Order) error { return o.Expire(now.Add(time.Minute)) }, domain.ErrConflict, domain.OrderPending},
		{"expire after ttl", func(o *domain.Order) error { return o.Expire(now.Add(holdTTL)) }, nil, domain.OrderExpired},
		{"a confirming order does not expire", func(o *domain.Order) error {
			_ = o.StartConfirmation(now.Add(time.Hour), now)
			return o.Expire(now.Add(2 * time.Hour))
		}, domain.ErrConflict, domain.OrderConfirming},
		{"cannot confirm cancelled", func(o *domain.Order) error {
			_ = o.Cancel(now)
			return o.StartConfirmation(now.Add(time.Hour), now)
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

func TestStartConfirmationExtendsTheHold(t *testing.T) {
	t.Parallel()
	e, seats := onSaleEvent(t)
	o, err := domain.NewOrder(uuid.New(), uuid.New(), &e, ids(seats[0]), holdTTL, now)
	if err != nil {
		t.Fatal(err)
	}
	until := now.Add(holdTTL + time.Hour)
	if err := o.StartConfirmation(until, now); err != nil || !o.ExpiresAt.Equal(until) {
		t.Fatalf("expires_at = %v (%v), want %v", o.ExpiresAt, err, until)
	}
	if err := o.FailConfirmation("", now); err == nil {
		t.Fatal("a failure needs a reason")
	}
}

func TestOrderAccess(t *testing.T) {
	t.Parallel()
	owner := uuid.New()
	o := domain.Order{UserID: owner}
	if !o.CanBeAccessedBy(owner, false) || o.CanBeAccessedBy(uuid.New(), false) || !o.CanBeAccessedBy(uuid.New(), true) {
		t.Error("only the owner or an admin may access an order")
	}
}

func TestSeatHoldability(t *testing.T) {
	t.Parallel()
	later := now.Add(time.Minute)
	tests := []struct {
		name          string
		seat          domain.Seat
		wantHoldable  bool
		wantEffective domain.SeatStatus
	}{
		{"available", domain.Seat{Status: domain.SeatAvailable}, true, domain.SeatAvailable},
		{"held, active", domain.Seat{Status: domain.SeatHeld, HeldUntil: &later}, false, domain.SeatHeld},
		{"held, expired exactly now", domain.Seat{Status: domain.SeatHeld, HeldUntil: &now}, true, domain.SeatAvailable},
		{"held without expiry (corrupt)", domain.Seat{Status: domain.SeatHeld}, false, domain.SeatHeld},
		{"sold", domain.Seat{Status: domain.SeatSold}, false, domain.SeatSold},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.seat.IsHoldable(now); got != tt.wantHoldable {
				t.Errorf("IsHoldable = %v, want %v", got, tt.wantHoldable)
			}
			if got := tt.seat.EffectiveStatus(now); got != tt.wantEffective {
				t.Errorf("EffectiveStatus = %s, want %s", got, tt.wantEffective)
			}
		})
	}
}
