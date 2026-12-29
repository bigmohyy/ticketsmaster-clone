package ratelimit

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// redisCallTimeout bounds one call to the rate limit Redis, like the cache's
// limit. Calls normally take well under a millisecond; the margin is for a
// burst right after startup, when many requests open connections at once
// (100ms was measured to be too tight for that). On failure, Fallback
// answers from memory and leaves Redis alone for its cool-down.
const redisCallTimeout = 200 * time.Millisecond

// prepareTimeout bounds Prepare, which runs once at startup: no request is
// waiting, so it can wait longer than a fan-facing call before deciding
// Redis is unreachable.
const prepareTimeout = 2 * time.Second

// redisKeyVersion is part of every key, following the project's key layout
// feature:thing:version:id (here ratelimit:<rule>:v1:<key>). Bump it if the
// stored format ever changes, so old keys are simply ignored.
const redisKeyVersion = "v1"

// Redis is a Limiter whose buckets live in Redis, so every API instance
// shares them and they survive a restart of the API.
//
// It uses the same token bucket as Memory, and the same Result numbers
// (newResult). Each check is one Lua script, which Redis runs atomically:
// no other command can run between reading a bucket and taking its token,
// so two API instances can never both take the last token.
//
// The time comes from the Redis server's clock (TIME), not each API
// instance's, so instances whose clocks differ still agree.
//
// It should run against a Redis that never evicts keys (noeviction): an
// evicted bucket would silently give its client a full one.
type Redis struct {
	client      *redis.Client
	callTimeout time.Duration // redisCallTimeout, unless WithCallTimeout
}

// NewRedis returns a limiter storing its buckets through client.
func NewRedis(client *redis.Client, opts ...Option) *Redis {
	o := newOptions(opts)
	return &Redis{client: client, callTimeout: o.callTimeout}
}

// Option changes how NewRedis's limiter or NewRedisLockout's lockout
// calls Redis.
type Option func(*options)

type options struct{ callTimeout time.Duration }

func newOptions(opts []Option) options {
	o := options{callTimeout: redisCallTimeout}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// WithCallTimeout gives every call d instead of redisCallTimeout's 200 ms.
// It is for other packages' tests that check what a real Redis does, not
// how fast, while the whole suite loads the machine (decided 2026-12-29,
// the flaky tests' round); give the client redisx.WithDialTimeout(d) too.
// The programs never use it.
func WithCallTimeout(d time.Duration) Option {
	return func(o *options) { o.callTimeout = d }
}

// tokenBucket is the token bucket from memory.go as a Redis script.
//
// The bucket is a hash with two fields: tokens (left at time last) and last
// (seconds, with fractions). A missing key is a full bucket, so a key is
// stored only while its bucket isn't full, and it expires exactly when the
// bucket would be full again: Redis cleans up by itself, no job needed.
//
//	KEYS[1] the bucket's key
//	ARGV[1] limit: the bucket size
//	ARGV[2] rate: tokens refilled per second
//	ARGV[3] "1" to take a token (Allow), "0" to only look (Peek)
//
// It returns {1 or 0 (allowed), tokens left as a string}. Redis turns Lua
// numbers into integers, which would drop the fraction, hence the string.
var tokenBucket = redis.NewScript(`
local limit = tonumber(ARGV[1])
local rate = tonumber(ARGV[2])
local consume = ARGV[3] == "1"

local t = redis.call("TIME")                -- {seconds, microseconds}
local now = tonumber(t[1]) + tonumber(t[2]) / 1000000

local state = redis.call("HMGET", KEYS[1], "tokens", "last")
local tokens = tonumber(state[1])
local last = tonumber(state[2])
if tokens == nil or last == nil then        -- no key: a full bucket
  tokens = limit
  last = now
end

-- Refill: the tokens earned since last, up to the bucket size.
local elapsed = now - last
if elapsed > 0 then
  tokens = math.min(limit, tokens + elapsed * rate)
end

local allowed = tokens >= 1
if allowed and consume then
  tokens = tokens - 1
  -- Store the bucket until it would be full again, then let it expire.
  -- (A Peek, or a refused action, changes nothing worth storing.)
  local ms_until_full = math.ceil((limit - tokens) / rate * 1000)
  -- %.6f keeps the microseconds: tostring() keeps only 14 digits, which
  -- would round a ~1.8e9-second time to 100µs.
  redis.call("HSET", KEYS[1], "tokens", tostring(tokens), "last", string.format("%.6f", now))
  redis.call("PEXPIRE", KEYS[1], ms_until_full)
end

return {allowed and 1 or 0, tostring(tokens)}
`)

// Allow counts one action for key under rule, if a token is available.
func (l *Redis) Allow(ctx context.Context, rule Rule, key string) (Result, error) {
	return l.check(ctx, rule, key, true)
}

// Peek reports whether an action for key would be allowed, without counting
// it and without storing anything.
func (l *Redis) Peek(ctx context.Context, rule Rule, key string) (Result, error) {
	return l.check(ctx, rule, key, false)
}

// Reset deletes key's bucket, so its next action starts with a full one.
func (l *Redis) Reset(ctx context.Context, rule Rule, key string) error {
	if err := rule.validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, l.callTimeout)
	defer cancel()
	if err := l.client.Del(ctx, redisKey(rule, key)).Err(); err != nil {
		return fmt.Errorf("rate limit reset %s: %w", rule.Name, err)
	}
	return nil
}

// check runs the script for key's bucket.
func (l *Redis) check(ctx context.Context, rule Rule, key string, consume bool) (Result, error) {
	if err := rule.validate(); err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, l.callTimeout)
	defer cancel()

	rate := rule.refillPerSecond()
	consumeArg := "0"
	if consume {
		consumeArg = "1"
	}
	// Run sends only the script's hash (EVALSHA) and falls back to sending
	// the whole script the first time, when Redis doesn't know it yet.
	reply, err := tokenBucket.Run(ctx, l.client, []string{redisKey(rule, key)},
		rule.Limit, strconv.FormatFloat(rate, 'g', -1, 64), consumeArg).Slice()
	if err != nil {
		return Result{}, fmt.Errorf("rate limit %s: %w", rule.Name, err)
	}
	if len(reply) != 2 {
		return Result{}, fmt.Errorf("rate limit %s: unexpected reply %v", rule.Name, reply)
	}
	// Anything unexpected is an error, never silently "refused".
	allowed, okAllowed := reply[0].(int64)
	tokensText, okTokens := reply[1].(string)
	if !okAllowed || !okTokens || (allowed != 0 && allowed != 1) {
		return Result{}, fmt.Errorf("rate limit %s: unexpected reply %v", rule.Name, reply)
	}
	tokens, err := strconv.ParseFloat(tokensText, 64)
	if err != nil {
		return Result{}, fmt.Errorf("rate limit %s: unreadable token count %q", rule.Name, tokensText)
	}
	return newResult(rule.Limit, rate, tokens, allowed == 1), nil
}

// Prepare loads the script into Redis and opens a connection, so the first
// requests after startup neither send the whole script nor wait for a new
// connection. Call it once at startup; an error only means Redis is not
// reachable yet (Fallback covers that), so it is safe to log and go on.
func (l *Redis) Prepare(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	if err := tokenBucket.Load(ctx, l.client).Err(); err != nil {
		return fmt.Errorf("load rate limit script: %w", err)
	}
	return nil
}

// Ping checks that the limits Redis answers. /readyz uses it.
func (l *Redis) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, l.callTimeout)
	defer cancel()
	return l.client.Ping(ctx).Err()
}

// redisKey is e.g. "ratelimit:client_anonymous:v1:203.0.113.7".
func redisKey(rule Rule, key string) string {
	return "ratelimit:" + rule.Name + ":" + redisKeyVersion + ":" + key
}
