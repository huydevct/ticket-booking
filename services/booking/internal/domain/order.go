package domain

import (
	"fmt"
	"time"

	"github.com/google/uuid"
)

// OrderStatus is the lifecycle state of an order.
//
//	pending ──confirm──▶ confirmed
//	   ├────cancel────▶ cancelled
//	   └────expire────▶ expired
type OrderStatus string

// Order statuses.
const (
	OrderPending   OrderStatus = "pending"
	OrderConfirmed OrderStatus = "confirmed"
	OrderCancelled OrderStatus = "cancelled"
	OrderExpired   OrderStatus = "expired"
)

// MaxSeatsPerOrder limits how many seats one order can contain.
const MaxSeatsPerOrder = 10

// OrderItem is one seat in an order, with the price captured at order time.
type OrderItem struct {
	SeatID      uuid.UUID
	PriceAmount int64
}

// Order is a user's purchase of one or more seats of a single event.
// Persistence and the hold/payment flow arrive in Phases 2–4; Phase 1 defines the model and its rules.
type Order struct {
	ID          uuid.UUID
	UserID      uuid.UUID
	EventID     uuid.UUID
	Items       []OrderItem
	TotalAmount int64
	Currency    string
	Status      OrderStatus
	ExpiresAt   time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// NewOrder creates a pending order for seats of an event that is on sale.
// Seat availability is NOT checked here: it must be enforced atomically by the
// seat hold mechanism (Phase 2), otherwise two buyers could pass the check at once.
func NewOrder(id, userID uuid.UUID, event *Event, seats []Seat, ttl time.Duration, now time.Time) (Order, error) {
	if !event.IsOnSale(now) {
		return Order{}, Conflict("event is not on sale")
	}
	if len(seats) == 0 {
		return Order{}, Invalid("seat_ids", "must contain at least one seat")
	}
	if len(seats) > MaxSeatsPerOrder {
		return Order{}, Invalid("seat_ids", fmt.Sprintf("must contain at most %d seats", MaxSeatsPerOrder))
	}

	items := make([]OrderItem, 0, len(seats))
	seen := make(map[uuid.UUID]struct{}, len(seats))
	var total int64
	for _, s := range seats {
		if s.EventID != event.ID {
			return Order{}, Invalid("seat_ids", "all seats must belong to the event")
		}
		if _, dup := seen[s.ID]; dup {
			return Order{}, Invalid("seat_ids", "must not contain duplicates")
		}
		seen[s.ID] = struct{}{}
		items = append(items, OrderItem{SeatID: s.ID, PriceAmount: s.PriceAmount})
		total += s.PriceAmount
	}

	return Order{
		ID:          id,
		UserID:      userID,
		EventID:     event.ID,
		Items:       items,
		TotalAmount: total,
		Currency:    event.Currency,
		Status:      OrderPending,
		ExpiresAt:   now.Add(ttl),
		CreatedAt:   now,
		UpdatedAt:   now,
	}, nil
}

// Confirm marks a pending, unexpired order as paid.
func (o *Order) Confirm(now time.Time) error {
	if o.Status != OrderPending {
		return Conflict(fmt.Sprintf("order is %s; only pending orders can be confirmed", o.Status))
	}
	if !now.Before(o.ExpiresAt) {
		return Conflict("order has expired")
	}
	o.Status = OrderConfirmed
	o.UpdatedAt = now
	return nil
}

// Cancel cancels a pending order.
func (o *Order) Cancel(now time.Time) error {
	if o.Status != OrderPending {
		return Conflict(fmt.Sprintf("order is %s; only pending orders can be cancelled", o.Status))
	}
	o.Status = OrderCancelled
	o.UpdatedAt = now
	return nil
}

// Expire marks a pending order whose hold time has passed as expired.
func (o *Order) Expire(now time.Time) error {
	if o.Status != OrderPending {
		return Conflict(fmt.Sprintf("order is %s; only pending orders can expire", o.Status))
	}
	if now.Before(o.ExpiresAt) {
		return Conflict("order has not expired yet")
	}
	o.Status = OrderExpired
	o.UpdatedAt = now
	return nil
}
