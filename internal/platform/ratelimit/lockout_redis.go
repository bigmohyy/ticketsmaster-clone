package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisLockout is a Lockout whose counts live in Redis (the limits Redis,
// which never evicts), shared by every API instance and kept across
// restarts. A key holds the attempt count, and expires when its window
// ends: Redis forgets the attempts by itself.
type RedisLockout struct {
	client      *redis.Client
	callTimeout time.Duration // redisCallTimeout, unless WithCallTimeout
}

// NewRedisLockout returns a lockout storing its counts through client.
func NewRedisLockout(client *redis.Client, opts ...Option) *RedisLockout {
	o := newOptions(opts)
	return &RedisLockout{client: client, callTimeout: o.callTimeout}
}

// attemptScript counts one attempt. It is one script so the count and its
// expiry can't be separated: with two commands, a crash in between would
// leave a count without an expiry, locking the key forever. The window
// opens at the first attempt: later ones never move the expiry.
//
//	KEYS[1] the key; ARGV[1] the window in milliseconds
//
// It returns {attempts, milliseconds until the window ends}.
var attemptScript = redis.NewScript(`
local attempts = redis.call("INCR", KEYS[1])
local ttl = redis.call("PTTL", KEYS[1])
if ttl < 0 then
  -- A new key (the first attempt), or one that somehow lost its expiry:
  -- open the window now.
  redis.call("PEXPIRE", KEYS[1], ARGV[1])
  ttl = tonumber(ARGV[1])
end
return {attempts, ttl}
`)

// refundScript takes back one attempt from the key's current window. DECR
// keeps the key's expiry, so the window's end doesn't move; the last
// attempt's refund deletes the key instead, so an empty count doesn't stay
// for the whole window (decided 2026-11-27, after review). A key that is
// gone (its window ended) or already at zero is left alone, so a refund
// never creates a key or goes negative. A late refund can come out of the
// window after its attempt's (see Lockout.Refund: accepted).
var refundScript = redis.NewScript(`
local attempts = tonumber(redis.call("GET", KEYS[1]) or "0")
if attempts > 1 then
  redis.call("DECR", KEYS[1])
elseif attempts == 1 then
  redis.call("DEL", KEYS[1])
end
return 0
`)

// peekScript reads a key's count and the time left in its window, in one
// call, writing nothing. A key that doesn't exist reads as {0, -2}.
//
//	KEYS[1] the key
//
// It returns {attempts, milliseconds until the window ends}.
var peekScript = redis.NewScript(`
local attempts = tonumber(redis.call("GET", KEYS[1]) or "0")
return {attempts, redis.call("PTTL", KEYS[1])}
`)

// Attempt counts one attempt, opening the window at the first one.
func (l *RedisLockout) Attempt(ctx context.Context, rule LockoutRule, key string) (Attempt, error) {
	if err := rule.validate(); err != nil {
		return Attempt{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, l.callTimeout)
	defer cancel()
	reply, err := attemptScript.Run(ctx, l.client, []string{lockoutKey(rule, key)}, rule.Window.Milliseconds()).Int64Slice()
	if err != nil {
		return Attempt{}, fmt.Errorf("lockout %s: %w", rule.Name, err)
	}
	if len(reply) != 2 {
		return Attempt{}, fmt.Errorf("lockout %s: unexpected reply %v", rule.Name, reply)
	}
	return Attempt{Count: int(reply[0]), ResetIn: time.Duration(reply[1]) * time.Millisecond}, nil
}

// Peek reports key's current window, without counting or creating a key.
func (l *RedisLockout) Peek(ctx context.Context, rule LockoutRule, key string) (Attempt, error) {
	if err := rule.validate(); err != nil {
		return Attempt{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, l.callTimeout)
	defer cancel()
	reply, err := peekScript.Run(ctx, l.client, []string{lockoutKey(rule, key)}).Int64Slice()
	if err != nil {
		return Attempt{}, fmt.Errorf("lockout peek %s: %w", rule.Name, err)
	}
	if len(reply) != 2 {
		return Attempt{}, fmt.Errorf("lockout peek %s: unexpected reply %v", rule.Name, reply)
	}
	if reply[0] <= 0 || reply[1] <= 0 {
		// No key, or (never in practice) one without an expiry: Attempt
		// would open a new window for it.
		return Attempt{}, nil
	}
	return Attempt{Count: int(reply[0]), ResetIn: time.Duration(reply[1]) * time.Millisecond}, nil
}

// Refund takes back one attempt of key's current window, if it has any.
func (l *RedisLockout) Refund(ctx context.Context, rule LockoutRule, key string) error {
	if err := rule.validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, l.callTimeout)
	defer cancel()
	if err := refundScript.Run(ctx, l.client, []string{lockoutKey(rule, key)}).Err(); err != nil {
		return fmt.Errorf("lockout refund %s: %w", rule.Name, err)
	}
	return nil
}

// Reset deletes key's count.
func (l *RedisLockout) Reset(ctx context.Context, rule LockoutRule, key string) error {
	if err := rule.validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, l.callTimeout)
	defer cancel()
	if err := l.client.Del(ctx, lockoutKey(rule, key)).Err(); err != nil {
		return fmt.Errorf("lockout reset %s: %w", rule.Name, err)
	}
	return nil
}

// Prepare loads the scripts into Redis, like Redis.Prepare. An error only
// means Redis isn't reachable yet: LockoutFallback covers that.
func (l *RedisLockout) Prepare(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	for _, s := range []*redis.Script{attemptScript, peekScript, refundScript} {
		if err := s.Load(ctx, l.client).Err(); err != nil {
			return fmt.Errorf("load lockout script: %w", err)
		}
	}
	return nil
}

// lockoutKey is e.g. "ratelimit:login_fail:v1:<email HMAC>:203.0.113.7",
// the same layout as the limiter's keys.
func lockoutKey(rule LockoutRule, key string) string {
	return "ratelimit:" + rule.Name + ":" + redisKeyVersion + ":" + key
}

// LockoutFallback is a Lockout that uses primary (Redis) and, while
// primary fails, backup (memory), with the same rules as Fallback (a
// cool-down, then one probe; see breaker): a lockout outage must neither
// take logins down nor switch the lockout off. While backup answers,
// attempts are counted per API instance, and the counts aren't copied to
// Redis afterwards.
//
// A timeout after Redis may have counted an attempt is answered from
// backup too, which then counts it as well: in two different stores, so it
// never counts twice in one. The worst case is a lockout one attempt
// early. (Fallback's limiter only Peeks at backup after a timeout instead;
// a lockout can't: the count must go up before the password is checked.)
type LockoutFallback struct {
	breaker
	primary Lockout
	backup  Lockout
}

// NewLockoutFallback returns a lockout using primary, or backup while
// primary is failing.
func NewLockoutFallback(primary, backup Lockout) *LockoutFallback {
	return &LockoutFallback{breaker: breaker{store: "lockout store", now: time.Now}, primary: primary, backup: backup}
}

// Stats returns the fallback's state, for metrics.
func (f *LockoutFallback) Stats() BreakerStats { return f.stats() }

// MarkUnavailable starts in the "primary is down" state, for when primary's
// startup check failed.
func (f *LockoutFallback) MarkUnavailable(ctx context.Context, err error) {
	f.failed(ctx, err)
}

// Attempt counts one attempt.
func (f *LockoutFallback) Attempt(ctx context.Context, rule LockoutRule, key string) (Attempt, error) {
	return fallbackCall(f, ctx, rule, key, Lockout.Attempt)
}

// Peek reports key's current window, from the store answering now. During
// an outage that is memory, which sees only what it counted itself, like
// Attempt.
func (f *LockoutFallback) Peek(ctx context.Context, rule LockoutRule, key string) (Attempt, error) {
	return fallbackCall(f, ctx, rule, key, Lockout.Peek)
}

// Refund takes back one attempt, in the store answering now, which may not
// be the store that counted it (an outage began or ended in between). Both
// ways are accepted (decided 2026-11-25):
//   - Counted in Redis, refunded in memory: memory has nothing to take
//     back, and Redis keeps the attempt. A lockout one attempt early.
//   - Counted in memory during an outage, refunded in Redis after it:
//     Redis's real count goes down by one, allowing one extra check. The
//     gain is bounded by the refunds in flight when the store switches.
func (f *LockoutFallback) Refund(ctx context.Context, rule LockoutRule, key string) error {
	_, err := fallbackCall(f, ctx, rule, key, func(l Lockout, ctx context.Context, rule LockoutRule, key string) (struct{}, error) {
		return struct{}{}, l.Refund(ctx, rule, key)
	})
	return err
}

// Reset forgets key's attempts in both stores, and always tries primary,
// even during a cool-down, like Fallback.Reset: backup may hold attempts
// from an outage, and a successful login must clear them everywhere.
// Errors from either are returned.
func (f *LockoutFallback) Reset(ctx context.Context, rule LockoutRule, key string) error {
	if err := rule.validate(); err != nil {
		return err
	}
	backupErr := f.backup.Reset(ctx, rule, key)
	primaryErr := f.primary.Reset(ctx, rule, key)
	switch {
	case primaryErr == nil:
		f.answered(ctx, false)
	case ctx.Err() == nil:
		f.failed(ctx, primaryErr)
	}
	return errors.Join(backupErr, primaryErr)
}

// fallbackCall asks primary when it is available, and backup otherwise. As
// in Fallback, the request's own context ending isn't primary's fault, and
// an invalid rule is a bug, not an outage. Any other error, timeouts
// included, is an outage: backup answers.
func fallbackCall[T any](f *LockoutFallback, ctx context.Context, rule LockoutRule, key string,
	op func(Lockout, context.Context, LockoutRule, string) (T, error)) (T, error) {
	var zero T
	if err := rule.validate(); err != nil {
		return zero, err
	}
	use, probe := f.tryPrimary()
	if !use {
		return op(f.backup, ctx, rule, key)
	}
	// As in Fallback.check: a panic in primary releases the probe slot.
	recorded := false
	defer func() {
		if !recorded {
			f.endProbe(probe)
		}
	}()
	got, err := op(f.primary, ctx, rule, key)
	recorded = true
	switch {
	case err == nil:
		f.answered(ctx, probe)
		return got, nil
	case ctx.Err() != nil:
		f.endProbe(probe)
		return zero, ctx.Err()
	default:
		f.failed(ctx, err)
		return op(f.backup, ctx, rule, key)
	}
}
