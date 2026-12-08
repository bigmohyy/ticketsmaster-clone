package cache

// This file is compiled only with the tests (it ends in _test.go but is in
// package cache, not cache_test), so it can give the tests something the
// real API never needs, without making it part of the package.

import (
	"context"
	"time"
)

// warmUpTimeout is how long a test may take to open its first connection.
const warmUpTimeout = 2 * time.Second

// WarmUp opens a connection to Redis and leaves it in the pool, so the
// test's calls that follow, each limited to 200ms (opTimeout) like a fan's
// request, measure the cache rather than how fast a first connection opens.
// When the whole test suite runs at once under -race, opening it (the TCP
// connect plus go-redis's handshake) can take longer than 200ms; the API
// itself has the same cost only at startup.
func WarmUp(ctx context.Context, r *Redis) error {
	ctx, cancel := context.WithTimeout(ctx, warmUpTimeout)
	defer cancel()
	return r.client.Ping(ctx).Err()
}

// SetBreakerClock gives r's breaker the clock now, so a test can pass its
// 5 s cool-down without waiting. Call it before r's first call.
func SetBreakerClock(r *Redis, now func() time.Time) {
	r.breaker.now = now
	r.breaker.lines = newBreaker(now).lines
}

// BreakerOpen reports whether r's breaker is open (skipping calls).
func BreakerOpen(r *Redis) bool {
	r.breaker.mu.Lock()
	defer r.breaker.mu.Unlock()
	return r.breaker.open
}

// CoolDown is the breaker's cool-down, for the tests.
const CoolDown = coolDown
