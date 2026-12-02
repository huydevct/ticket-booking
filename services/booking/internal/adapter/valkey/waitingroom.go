package valkey

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/huydevct/ticket-booking/services/booking/internal/app"
)

// queueScript joins (optionally) and reads a waiting room in one atomic step (ADR-0014).
//
// The queue is a sorted set user → join sequence number: first come, first served, and a second
// join keeps the user's place. Nobody is ever removed, so ranks are stable and "the first
// `admitted` ranks are in".
//
// Time is cut into windows of TICK; each window grants BATCH admissions, handed to the head of the
// queue as calls come in. A window's unused admissions are lost when it ends (no banking): a crowd
// arriving after a quiet period is still let in at the steady rate, never all at once. Everything
// is computed on each call — no background job, and any number of API replicas share the state.
// Waiting clients poll (Retry-After ≤ one window), which keeps admissions flowing.
//
// KEYS: [1] queue zset, [2] join sequence, [3] state hash {admitted, window, used}.
// ARGV: [1] user, [2] now (ms), [3] tick (ms), [4] batch, [5] join "1"/"0", [6] expire at (ms, join only).
// Expiry is (re)set only by joins; reads keep the keys' TTL (HSET does not clear it).
// Returns {rank (-1 = not in queue), size, admitted}.
var queueScript = redis.NewScript(`
local q, seq, st = KEYS[1], KEYS[2], KEYS[3]
local user, now, tick, batch = ARGV[1], tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4])
local join = ARGV[5] == '1'
if join and not redis.call('ZSCORE', q, user) then
  redis.call('ZADD', q, redis.call('INCR', seq), user)
end
local size = redis.call('ZCARD', q)
if size == 0 then return {-1, 0, 0} end

local s = redis.call('HMGET', st, 'admitted', 'window', 'used')
local admitted = tonumber(s[1]) or 0
local window = tonumber(s[2]) or now -- the first visitor opens the room
local used = tonumber(s[3]) or 0
if now >= window + tick then
  -- a new window: a fresh batch; the windows in between are gone
  window = window + math.floor((now - window) / tick) * tick
  used = 0
end
local n = math.min(size - admitted, batch - used)
if n > 0 then
  admitted, used = admitted + n, used + n
end
redis.call('HSET', st, 'admitted', admitted, 'window', window, 'used', used)
if join then
  for _, k in ipairs(KEYS) do redis.call('PEXPIREAT', k, ARGV[6]) end
end

local rank = redis.call('ZRANK', q, user)
if not rank then return {-1, size, admitted} end
return {rank, size, admitted}
`)

// WaitingRoom implements app.WaitingRoom on Valkey. It admits Batch users every Tick.
type WaitingRoom struct {
	client *redis.Client
	tick   time.Duration
	batch  int
}

// NewWaitingRoom returns a waiting room that admits batch users every tick.
func NewWaitingRoom(client *redis.Client, batch int, tick time.Duration) *WaitingRoom {
	return &WaitingRoom{client: client, tick: tick, batch: batch}
}

// Enter implements app.WaitingRoom.
func (w *WaitingRoom) Enter(ctx context.Context, eventID, userID uuid.UUID, now, closesAt time.Time) (app.QueuePlace, error) {
	place, _, err := w.run(ctx, eventID, userID, now, true, closesAt)
	return place, err
}

// Place implements app.WaitingRoom.
func (w *WaitingRoom) Place(ctx context.Context, eventID, userID uuid.UUID, now time.Time) (app.QueuePlace, bool, error) {
	return w.run(ctx, eventID, userID, now, false, time.Time{})
}

func (w *WaitingRoom) run(ctx context.Context, eventID, userID uuid.UUID, now time.Time, join bool, closesAt time.Time) (app.QueuePlace, bool, error) {
	// One hash tag per event: the three keys stay in one slot if this ever runs on Valkey Cluster.
	prefix := "booking:waiting-room:{" + eventID.String() + "}:"
	joinArg := "0"
	if join {
		joinArg = "1"
	}
	res, err := queueScript.Run(ctx, w.client,
		[]string{prefix + "queue", prefix + "seq", prefix + "state"},
		userID.String(), now.UnixMilli(), w.tick.Milliseconds(), w.batch, joinArg, closesAt.UnixMilli(),
	).Int64Slice()
	if err != nil {
		return app.QueuePlace{}, false, fmt.Errorf("waiting room: %w", err)
	}
	if len(res) != 3 {
		return app.QueuePlace{}, false, errors.New("waiting room: unexpected script result")
	}
	rank, size, admitted := res[0], res[1], res[2]
	if rank < 0 {
		return app.QueuePlace{}, false, nil
	}
	place := app.QueuePlace{Size: int(size)}
	if rank < admitted {
		place.Admitted = true
		return place, true, nil
	}
	place.Ahead = int(rank - admitted)
	// Users rank-admitted .. rank go in over the next ceil((ahead+1)/batch) ticks.
	place.Wait = time.Duration((place.Ahead/w.batch)+1) * w.tick
	return place, true, nil
}
