package domain

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
)

// OrderStatus is the lifecycle state of an order.
//
//	pending ──confirm──▶ confirming ──paid──────────▶ confirmed
//	   │                     └──payment failed / ───▶ failed (seats released, money refunded if taken)
//	   │                        timed out
//	   ├────cancel────▶ cancelled
//	   └────expire────▶ expired
//
// While confirming, the payment saga owns the order: it cannot be cancelled and does not expire.
type OrderStatus string

// Order statuses.
const (
	OrderPending    OrderStatus = "pending"
	OrderConfirming OrderStatus = "confirming"
	OrderConfirmed  OrderStatus = "confirmed"
	OrderCancelled  OrderStatus = "cancelled"
	OrderExpired    OrderStatus = "expired"
	OrderFailed     OrderStatus = "failed"
)

// Reasons an order failed (Order.FailureReason).
const (
	FailurePaymentDeclined = "payment_declined" // suffixed with the bank's reason, e.g. payment_declined:insufficient_funds
	FailurePaymentTimeout  = "payment_timeout"  // no answer from payment in time: compensated (released + refunded)
	FailureSeatsLost       = "seats_lost"       // paid, but the seats were no longer held: compensated
)

// MaxSeatsPerOrder limits how many seats one order can contain.
const MaxSeatsPerOrder = 10

// OrderItem is one seat in an order, with the price captured when the seat was held.
type OrderItem struct {
	SeatID      uuid.UUID
	PriceAmount int64
}

// Order is a user's purchase of one or more seats of a single event.
// While pending, its seats are held for the user until ExpiresAt.
type Order struct {
	ID            uuid.UUID
	UserID        uuid.UUID
	EventID       uuid.UUID
	Items         []OrderItem // sorted by SeatID
	TotalAmount   int64
	Currency      string
	Status        OrderStatus
	FailureReason string // set when failed
	// ExpiresAt is the end of the seat hold. Starting the confirmation extends it so the seats stay
	// held while the payment runs.
	ExpiresAt      time.Time
	IdempotencyKey string
	RequestHash    []byte
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// NewOrder validates a seat selection for an event that is on sale and creates a pending order
// whose items carry no price yet. Prices are filled by AttachSeats once the seats are held.
//
// Seat availability is NOT checked here: it must be enforced atomically by the seat hold
// mechanism, otherwise two buyers could both pass the check at the same time.
func NewOrder(id, userID uuid.UUID, event *Event, seatIDs []uuid.UUID, ttl time.Duration, now time.Time) (Order, error) {
	if !event.IsOnSale(now) {
		return Order{}, Conflict("event is not on sale")
	}
	ids, err := normalizeSeatSelection(seatIDs)
	if err != nil {
		return Order{}, err
	}
	items := make([]OrderItem, len(ids))
	for i, sid := range ids {
		items[i] = OrderItem{SeatID: sid}
	}
	return Order{
		ID:        id,
		UserID:    userID,
		EventID:   event.ID,
		Items:     items,
		Currency:  event.Currency,
		Status:    OrderPending,
		ExpiresAt: now.Add(ttl),
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}

// normalizeSeatSelection validates and sorts seat IDs. Sorting gives every transaction the same
// lock order on seat rows, which prevents deadlocks between overlapping orders.
func normalizeSeatSelection(seatIDs []uuid.UUID) ([]uuid.UUID, error) {
	if len(seatIDs) == 0 {
		return nil, Invalid("seat_ids", "must contain at least one seat")
	}
	if len(seatIDs) > MaxSeatsPerOrder {
		return nil, Invalid("seat_ids", fmt.Sprintf("must contain at most %d seats", MaxSeatsPerOrder))
	}
	ids := slices.Clone(seatIDs)
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	for i := range ids {
		if ids[i] == uuid.Nil {
			return nil, Invalid("seat_ids", "must not contain empty IDs")
		}
		if i > 0 && ids[i] == ids[i-1] {
			return nil, Invalid("seat_ids", "must not contain duplicates")
		}
	}
	return ids, nil
}

// SeatIDs returns the seat IDs of the order, sorted.
func (o *Order) SeatIDs() []uuid.UUID {
	ids := make([]uuid.UUID, len(o.Items))
	for i, it := range o.Items {
		ids[i] = it.SeatID
	}
	return ids
}

// AttachSeats records the held seats: it captures each seat's price and computes the total.
// The seats must be exactly the selected ones and belong to the order's event.
func (o *Order) AttachSeats(seats []Seat) error {
	if len(seats) != len(o.Items) {
		return fmt.Errorf("attach seats: got %d seats for %d items", len(seats), len(o.Items))
	}
	byID := make(map[uuid.UUID]Seat, len(seats))
	for _, s := range seats {
		if s.EventID != o.EventID {
			return fmt.Errorf("attach seats: seat %s belongs to another event", s.ID)
		}
		byID[s.ID] = s
	}
	var total int64
	for i := range o.Items {
		s, ok := byID[o.Items[i].SeatID]
		if !ok {
			return fmt.Errorf("attach seats: seat %s was not selected", o.Items[i].SeatID)
		}
		o.Items[i].PriceAmount = s.PriceAmount
		total += s.PriceAmount
	}
	o.TotalAmount = total
	return nil
}

// CanBeAccessedBy reports whether the user may see or act on the order.
func (o *Order) CanBeAccessedBy(userID uuid.UUID, admin bool) bool {
	return admin || o.UserID == userID
}

// StartConfirmation hands a pending, unexpired order to the payment saga. The hold is extended to
// holdUntil so the seats cannot be taken while the payment runs.
func (o *Order) StartConfirmation(holdUntil, now time.Time) error {
	if o.Status != OrderPending {
		return Conflict(fmt.Sprintf("order is %s; only pending orders can be confirmed", o.Status))
	}
	if !now.Before(o.ExpiresAt) {
		return Conflict("order has expired")
	}
	if holdUntil.After(o.ExpiresAt) {
		o.ExpiresAt = holdUntil
	}
	o.Status = OrderConfirming
	o.UpdatedAt = now
	return nil
}

// CompleteConfirmation marks a confirming order as paid and confirmed.
func (o *Order) CompleteConfirmation(now time.Time) error {
	if o.Status != OrderConfirming {
		return Conflict(fmt.Sprintf("order is %s; only confirming orders can be completed", o.Status))
	}
	o.Status = OrderConfirmed
	o.UpdatedAt = now
	return nil
}

// FailConfirmation marks a confirming order as failed for the given reason.
func (o *Order) FailConfirmation(reason string, now time.Time) error {
	if o.Status != OrderConfirming {
		return Conflict(fmt.Sprintf("order is %s; only confirming orders can fail", o.Status))
	}
	if reason == "" {
		return errors.New("fail confirmation: a reason is required")
	}
	o.Status = OrderFailed
	o.FailureReason = reason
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
