package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// SeatHolder marks seats as held by an order inside the order's transaction.
// Implementations differ only in how they stop two orders from winning the same seat (see ADR-0005).
type SeatHolder interface {
	Name() string
	// Hold returns the held seats, or a domain conflict naming the seats that could not be held.
	Hold(ctx context.Context, repos Repositories, req HoldRequest) ([]domain.Seat, error)
}

// Hold strategy names, as used by the HOLD_STRATEGY setting.
const (
	StrategyConditional = "conditional"
	StrategyPessimistic = "pessimistic"
	StrategyRedis       = "redis"
)

// ConditionalHolder holds seats with one atomic conditional UPDATE.
// The database row locks taken by the UPDATE itself are the only synchronization.
type ConditionalHolder struct{}

// Name implements SeatHolder.
func (ConditionalHolder) Name() string { return StrategyConditional }

// Hold implements SeatHolder.
func (ConditionalHolder) Hold(ctx context.Context, repos Repositories, req HoldRequest) ([]domain.Seat, error) {
	held, err := repos.Seats.HoldConditional(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(held) != len(req.SeatIDs) {
		// Some seats did not match the WHERE clause. Returning an error rolls back the whole
		// transaction, which also un-holds the seats this statement did update.
		return nil, unavailable(req.SeatIDs, held)
	}
	return held, nil
}

// PessimisticHolder locks the seat rows with SELECT ... FOR UPDATE, checks them in Go, then updates.
type PessimisticHolder struct{}

// Name implements SeatHolder.
func (PessimisticHolder) Name() string { return StrategyPessimistic }

// Hold implements SeatHolder.
func (PessimisticHolder) Hold(ctx context.Context, repos Repositories, req HoldRequest) ([]domain.Seat, error) {
	seats, err := repos.Seats.LockForUpdate(ctx, req.EventID, req.SeatIDs)
	if err != nil {
		return nil, err
	}
	// Rows are locked: nobody can change them until we commit, so a plain check is safe.
	return checkAndMark(ctx, repos, req, seats)
}

// RedisHolder relies on a distributed lock (SeatLocker, taken before the transaction) instead of
// database row locks. The fencing token in req.Fence protects against a lock that expired mid-flight.
type RedisHolder struct{}

// Name implements SeatHolder.
func (RedisHolder) Name() string { return StrategyRedis }

// Hold implements SeatHolder.
func (RedisHolder) Hold(ctx context.Context, repos Repositories, req HoldRequest) ([]domain.Seat, error) {
	if req.Fence == 0 {
		return nil, fmt.Errorf("redis hold strategy requires a fencing token")
	}
	seats, err := repos.Seats.GetByIDs(ctx, req.EventID, req.SeatIDs)
	if err != nil {
		return nil, err
	}
	return checkAndMark(ctx, repos, req, seats)
}

// checkAndMark verifies that every requested seat exists and is holdable, then marks them held.
func checkAndMark(ctx context.Context, repos Repositories, req HoldRequest, seats []domain.Seat) ([]domain.Seat, error) {
	holdable := make([]domain.Seat, 0, len(seats))
	for _, s := range seats {
		if s.IsHoldable(req.Now) {
			holdable = append(holdable, s)
		}
	}
	if len(holdable) != len(req.SeatIDs) {
		return nil, unavailable(req.SeatIDs, holdable)
	}

	updated, err := repos.Seats.MarkHeld(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(updated) != len(req.SeatIDs) {
		// Only possible with fencing: a client with a newer token wrote these rows, so our lock expired.
		return nil, domain.Conflict("seat lock expired before the hold was written; please retry")
	}
	for i := range holdable {
		holdable[i].Status = domain.SeatHeld
		holdable[i].OrderID = &req.OrderID
		holdable[i].HeldUntil = &req.HeldUntil
	}
	return holdable, nil
}

// unavailable builds a conflict error listing the requested seats that were not obtained.
func unavailable(requested []uuid.UUID, got []domain.Seat) error {
	have := make(map[uuid.UUID]bool, len(got))
	for _, s := range got {
		have[s.ID] = true
	}
	missing := make([]string, 0, len(requested))
	for _, id := range requested {
		if !have[id] {
			missing = append(missing, id.String())
		}
	}
	slices.Sort(missing)
	return domain.Conflict("seats are not available: " + strings.Join(missing, ", "))
}
