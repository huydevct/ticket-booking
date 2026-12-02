// Package valkey implements a distributed seat lock on Valkey (Redis-compatible).
package valkey

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
)

// Connect parses a redis:// URL, connects and pings.
func Connect(ctx context.Context, url string) (*redis.Client, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse valkey url: %w", err)
	}
	c := redis.NewClient(opts)
	c.AddHook(tracingHook{tracer: tracing.Tracer("valkey")})
	if err := c.Ping(ctx).Err(); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("ping valkey: %w", err)
	}
	return c, nil
}

const fenceKey = "booking:seat-lock:fence"

// lockScript locks every key or none, atomically (Valkey runs a script without interleaving).
// It returns a new fencing token (a counter that only grows), or 0 if any key is already locked.
//
// KEYS: the seat lock keys followed by the fence counter key. ARGV: [1] owner token, [2] TTL in ms.
var lockScript = redis.NewScript(`
local n = #KEYS - 1
for i = 1, n do
  if redis.call('EXISTS', KEYS[i]) == 1 then return 0 end
end
for i = 1, n do
  redis.call('SET', KEYS[i], ARGV[1], 'PX', ARGV[2])
end
return redis.call('INCR', KEYS[n + 1])
`)

// unlockScript deletes only the keys still owned by this token, so a client whose lock expired
// can never delete a lock that someone else acquired afterwards.
var unlockScript = redis.NewScript(`
for i = 1, #KEYS do
  if redis.call('GET', KEYS[i]) == ARGV[1] then redis.call('DEL', KEYS[i]) end
end
return 1
`)

// SeatLocker implements app.SeatLocker.
//
// The lock TTL only bounds how long a crashed client blocks a seat. Correctness does not depend
// on it: if a lock expires while its owner is still working, the fencing token stored on the seat
// row makes the stale owner's database write fail.
type SeatLocker struct {
	client *redis.Client
	ttl    time.Duration
	logger *slog.Logger
}

// NewSeatLocker returns a SeatLocker whose locks expire after ttl.
func NewSeatLocker(client *redis.Client, ttl time.Duration, logger *slog.Logger) *SeatLocker {
	return &SeatLocker{client: client, ttl: ttl, logger: logger}
}

// Lock implements app.SeatLocker.
func (l *SeatLocker) Lock(ctx context.Context, seatIDs []uuid.UUID) (int64, func(context.Context), error) {
	keys := make([]string, 0, len(seatIDs)+1)
	for _, id := range seatIDs {
		keys = append(keys, "booking:seat-lock:"+id.String())
	}
	keys = append(keys, fenceKey)
	owner := uuid.NewString()

	fence, err := lockScript.Run(ctx, l.client, keys, owner, strconv.FormatInt(l.ttl.Milliseconds(), 10)).Int64()
	if err != nil {
		return 0, nil, fmt.Errorf("run lock script: %w", err)
	}
	if fence == 0 {
		return 0, nil, app.ErrSeatsLocked
	}

	seatKeys := keys[:len(keys)-1]
	unlock := func(ctx context.Context) {
		if err := unlockScript.Run(ctx, l.client, seatKeys, owner).Err(); err != nil && !errors.Is(err, redis.Nil) {
			// Not fatal: the locks expire on their own after the TTL.
			l.logger.WarnContext(ctx, "release seat locks", slog.Any("error", err))
		}
	}
	return fence, unlock, nil
}
