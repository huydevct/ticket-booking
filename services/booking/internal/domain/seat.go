package domain

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// SeatStatus is the sale state of a seat.
type SeatStatus string

// Seat statuses.
const (
	SeatAvailable SeatStatus = "available"
	SeatHeld      SeatStatus = "held"
	SeatSold      SeatStatus = "sold"
)

// Limits for seat creation.
const (
	MaxSeatsPerRequest = 5000
	MaxSeatNumber      = 9999
	MaxSeatPrice       = 1_000_000_000_000 // in minor units
)

// Seat is one sellable seat of an event.
type Seat struct {
	ID          uuid.UUID
	EventID     uuid.UUID
	Section     string
	Row         string
	Number      int
	PriceAmount int64 // minor units of the event currency
	Status      SeatStatus
	OrderID     *uuid.UUID // order holding or owning the seat; nil when available
	HeldUntil   *time.Time // set while held
	// Version increases on every status change; realtime clients use it to order updates.
	Version   int64
	CreatedAt time.Time
}

// SeatState is the status of a seat after a change, as published to the realtime service.
type SeatState struct {
	SeatID  uuid.UUID
	EventID uuid.UUID
	Status  SeatStatus
	Version int64
}

// IsHoldable reports whether a new order may hold the seat at now: it is available,
// or it is held by a hold that has already expired (lazy reclaim — no need to wait for the expiry worker).
func (s Seat) IsHoldable(now time.Time) bool {
	switch s.Status {
	case SeatAvailable:
		return true
	case SeatHeld:
		return s.HeldUntil != nil && !now.Before(*s.HeldUntil)
	case SeatSold:
		return false
	}
	return false
}

// EffectiveStatus is the status buyers should see: an expired hold counts as available.
func (s Seat) EffectiveStatus(now time.Time) SeatStatus {
	if s.Status == SeatHeld && s.IsHoldable(now) {
		return SeatAvailable
	}
	return s.Status
}

// SeatRow describes a contiguous range of seats in one row, e.g. section A, row 3, seats 1–20.
type SeatRow struct {
	Section     string
	Row         string
	FromNumber  int
	ToNumber    int
	PriceAmount int64
}

type seatPosition struct {
	section, row string
	number       int
}

// NewSeats expands seat rows into seats, validating every row and rejecting duplicates within the request.
// Duplicates against seats already stored are caught by the database unique constraint.
func NewSeats(eventID uuid.UUID, rows []SeatRow, newID func() uuid.UUID, now time.Time) ([]Seat, error) {
	var v Validator
	v.Check(len(rows) > 0, "rows", "must contain at least one row")

	total := 0
	for i := range rows {
		r := &rows[i]
		r.Section = strings.TrimSpace(r.Section)
		r.Row = strings.TrimSpace(r.Row)
		f := fmt.Sprintf("rows[%d]", i)

		v.Check(r.Section != "" && utf8.RuneCountInString(r.Section) <= 50, f+".section", "must be 1-50 characters")
		v.Check(r.Row != "" && utf8.RuneCountInString(r.Row) <= 10, f+".row", "must be 1-10 characters")
		v.Check(r.FromNumber >= 1 && r.FromNumber <= MaxSeatNumber, f+".from", "must be between 1 and 9999")
		v.Check(r.ToNumber >= r.FromNumber && r.ToNumber <= MaxSeatNumber, f+".to", "must be between from and 9999")
		v.Check(r.PriceAmount >= 0 && r.PriceAmount <= MaxSeatPrice, f+".price", "must be between 0 and 1000000000000")
		if r.ToNumber >= r.FromNumber {
			total += r.ToNumber - r.FromNumber + 1
		}
	}
	v.Check(total <= MaxSeatsPerRequest, "rows", "must describe at most 5000 seats per request")
	if err := v.Err(); err != nil {
		return nil, err
	}

	seen := make(map[seatPosition]struct{}, total)
	seats := make([]Seat, 0, total)
	for _, r := range rows {
		for n := r.FromNumber; n <= r.ToNumber; n++ {
			pos := seatPosition{r.Section, r.Row, n}
			if _, dup := seen[pos]; dup {
				return nil, Invalid("rows", fmt.Sprintf("seat %s/%s/%d is listed more than once", r.Section, r.Row, n))
			}
			seen[pos] = struct{}{}
			seats = append(seats, Seat{
				ID:          newID(),
				EventID:     eventID,
				Section:     r.Section,
				Row:         r.Row,
				Number:      n,
				PriceAmount: r.PriceAmount,
				Status:      SeatAvailable,
				CreatedAt:   now,
			})
		}
	}
	return seats, nil
}
