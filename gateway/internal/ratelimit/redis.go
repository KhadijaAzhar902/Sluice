package ratelimit

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// admitScript checks the token window and budget, then applies GCRA for the request
// rate, all atomically. GCRA stores one value per key: the theoretical arrival time.
//
// KEYS: 1 gcra key, 2 token window key, 3 monthly spend key
// ARGV: 1 now (µs), 2 emission interval (µs), 3 burst, 4 tpm, 5 budget (µ$)
// Returns {reason, retry_after_ms, remaining}.
var admitScript = redis.NewScript(`
local now = tonumber(ARGV[1])
local interval = tonumber(ARGV[2])
local burst = tonumber(ARGV[3])
local tpm = tonumber(ARGV[4])
local budget = tonumber(ARGV[5])

if budget > 0 then
  local spent = tonumber(redis.call('GET', KEYS[3]) or '0')
  if spent >= budget then return {3, -1, 0} end
end
if tpm > 0 then
  local used = tonumber(redis.call('GET', KEYS[2]) or '0')
  if used >= tpm then return {2, -1, 0} end
end

local tolerance = interval * burst
local tat = tonumber(redis.call('GET', KEYS[1]) or '0')
if tat < now then tat = now end
local new_tat = tat + interval
local allow_at = new_tat - tolerance
if now < allow_at then
  return {1, math.ceil((allow_at - now) / 1000), 0}
end
redis.call('SET', KEYS[1], new_tat, 'PX', math.ceil((new_tat - now) / 1000) + 1)
return {0, 0, math.floor((now + tolerance - new_tat) / interval)}
`)

// Redis is a Limiter backed by a single Redis (or a primary behind Sentinel). The
// keys of one request live in different slots, so Redis Cluster is not supported.
type Redis struct {
	rdb *redis.Client
	now func() time.Time
}

// NewRedis returns a Redis limiter.
func NewRedis(rdb *redis.Client) *Redis {
	return &Redis{rdb: rdb, now: time.Now}
}

func keys(l Limits, now time.Time) (gcra, tokens, spend string) {
	minute, month := window(now)
	return "sluice:rl:" + l.KeyID,
		fmt.Sprintf("sluice:tpm:%s:%d", l.KeyID, minute),
		fmt.Sprintf("sluice:spend:%s:%s", l.TenantID, month)
}

// Admit implements Limiter.
func (r *Redis) Admit(ctx context.Context, l Limits) (Decision, error) {
	now := r.now()
	g, t, s := keys(l, now)
	rpm := max(l.RPM, 1)
	// At least 1µs: with a zero interval GCRA has no tolerance, and requests whose
	// timestamps reach Redis slightly out of order would reject each other.
	interval := max(int64(time.Minute/time.Microsecond)/int64(rpm), 1)
	res, err := admitScript.Run(ctx, r.rdb, []string{g, t, s},
		now.UnixMicro(), interval, rpm, l.TPM, l.BudgetMicros).Int64Slice()
	if err != nil {
		return Decision{}, err
	}
	d := Decision{Reason: Reason(res[0]), Remaining: max(int(res[2]), 0)}
	switch d.Reason {
	case RequestRate:
		d.RetryAfter = time.Duration(res[1]) * time.Millisecond
	case TokenRate:
		d.RetryAfter = untilNextMinute(now)
	case Budget:
		d.RetryAfter = untilNextMonth(now)
	}
	return d, nil
}

// Charge implements Limiter.
func (r *Redis) Charge(ctx context.Context, l Limits, tokens int, costMicros int64) error {
	now := r.now()
	_, t, s := keys(l, now)
	_, err := r.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		if tokens > 0 {
			p.IncrBy(ctx, t, int64(tokens))
			p.Expire(ctx, t, 2*time.Minute)
		}
		if costMicros > 0 {
			p.IncrBy(ctx, s, costMicros)
			p.Expire(ctx, s, 40*24*time.Hour)
		}
		return nil
	})
	return err
}

// Spent returns the tenant's spend this month in micro-dollars.
func (r *Redis) Spent(ctx context.Context, tenant string) (int64, error) {
	_, s := window(r.now())
	v, err := r.rdb.Get(ctx, fmt.Sprintf("sluice:spend:%s:%s", tenant, s)).Int64()
	if err == redis.Nil {
		return 0, nil
	}
	return v, err
}
