package valkey

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/huydevct/ticket-booking/services/booking/internal/app"
)

// bucketScript is a token bucket (ADR-0014): the bucket holds up to burst tokens and refills at
// rate tokens per second; a request takes one token or is refused. Refill is computed from the
// elapsed time on each call, so nothing runs in the background. All API replicas share the bucket.
//
// KEYS: [1] bucket hash {tokens, ts}. ARGV: [1] rate per second, [2] burst, [3] now (ms).
// Returns {allowed 0/1, tokens left (floored), retry after (ms)}.
var bucketScript = redis.NewScript(`
local rate, burst, now = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])
local b = redis.call('HMGET', KEYS[1], 'tokens', 'ts')
local tokens = tonumber(b[1]) or burst
local ts = tonumber(b[2]) or now
if now > ts then
  tokens = math.min(burst, tokens + (now - ts) * rate / 1000)
  ts = now
end
local allowed, wait = 0, 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
else
  wait = math.ceil((1 - tokens) * 1000 / rate)
end
redis.call('HSET', KEYS[1], 'tokens', tostring(tokens), 'ts', ts)
-- once the bucket would be full again the key carries no information: let it expire
redis.call('PEXPIRE', KEYS[1], math.ceil(burst * 1000 / rate) + 1000)
return {allowed, math.floor(tokens), wait}
`)

// RateLimiter is a per-key token bucket on Valkey.
type RateLimiter struct {
	client *redis.Client
	rate   float64
	burst  int
	now    func() time.Time
}

// NewRateLimiter allows burst requests at once and rate requests per second on average, per key.
func NewRateLimiter(client *redis.Client, rate float64, burst int, now func() time.Time) *RateLimiter {
	return &RateLimiter{client: client, rate: rate, burst: burst, now: now}
}

// Allow implements app.RateLimiter: it takes one token from the bucket of key.
func (l *RateLimiter) Allow(ctx context.Context, key string) (app.RateDecision, error) {
	res, err := bucketScript.Run(ctx, l.client, []string{"booking:rate-limit:" + key},
		strconv.FormatFloat(l.rate, 'f', -1, 64), l.burst, l.now().UnixMilli()).Int64Slice()
	if err != nil {
		return app.RateDecision{}, fmt.Errorf("rate limit: %w", err)
	}
	if len(res) != 3 {
		return app.RateDecision{}, errors.New("rate limit: unexpected script result")
	}
	return app.RateDecision{
		Allowed: res[0] == 1, Remaining: int(res[1]), RetryAfter: time.Duration(res[2]) * time.Millisecond, Limit: l.burst,
	}, nil
}
