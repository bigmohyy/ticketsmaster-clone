package ratelimit

import (
	"context"
	"math"
	"sync"
	"time"
)

// evictionSample is how many buckets are looked at when the table is full;
// the least recently used of them is removed. Looking at a few random ones
// is nearly as good as finding the true oldest, and stays fast however big
// the table is (Redis evicts keys the same way).
const evictionSample = 5

// Memory is a Limiter that keeps buckets in this process's memory.
//
// It is safe for concurrent use. Counts are per process: with several API
// instances, each has its own, so a client effectively gets the limit once
// per instance. Redis (redis.go) is shared by every instance; Fallback
// uses Memory when Redis is unavailable.
//
// Memory use is bounded two ways: buckets that have refilled completely are
// removed by RunCleanup (a full bucket is the same as no bucket), and the
// table never holds more than maxKeys buckets.
type Memory struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	maxKeys int
	now     func() time.Time // replaced in tests
}

// bucket is one key's state. It stores its rule's numbers so cleanup can
// tell when it has refilled, without knowing the rule.
type bucket struct {
	tokens float64   // tokens left at time last
	last   time.Time // when tokens was last brought up to date
	limit  float64
	rate   float64 // tokens per second
}

// NewMemory returns an empty in-memory limiter holding at most maxKeys
// buckets. Start RunCleanup alongside it.
func NewMemory(maxKeys int) *Memory {
	if maxKeys < 1 {
		maxKeys = 1
	}
	return &Memory{
		buckets: make(map[string]*bucket),
		maxKeys: maxKeys,
		now:     time.Now,
	}
}

// Allow counts one action for key under rule, if a token is available.
func (m *Memory) Allow(_ context.Context, rule Rule, key string) (Result, error) {
	return m.check(rule, key, true)
}

// Peek reports whether an action for key would be allowed, without counting.
func (m *Memory) Peek(_ context.Context, rule Rule, key string) (Result, error) {
	return m.check(rule, key, false)
}

// Reset removes key's bucket, so its next action starts with a full one.
func (m *Memory) Reset(_ context.Context, rule Rule, key string) error {
	if err := rule.validate(); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.buckets, rule.Name+":"+key)
	m.mu.Unlock()
	return nil
}

// check brings key's bucket up to date and, if consume is true and a token
// is available, takes one.
func (m *Memory) check(rule Rule, key string, consume bool) (Result, error) {
	if err := rule.validate(); err != nil {
		return Result{}, err
	}
	fullKey := rule.Name + ":" + key
	now := m.now()

	m.mu.Lock()
	defer m.mu.Unlock()

	b, ok := m.buckets[fullKey]
	if !ok {
		// A new key starts with a full bucket. A Peek doesn't store it:
		// looking must not use memory.
		b = &bucket{tokens: float64(rule.Limit), last: now, limit: float64(rule.Limit), rate: rule.refillPerSecond()}
		if consume {
			m.makeRoom()
			m.buckets[fullKey] = b
		}
	}
	b.refill(now)

	allowed := b.tokens >= 1
	if allowed && consume {
		b.tokens--
	}
	return b.result(rule.Limit, allowed), nil
}

// refill adds the tokens earned since last, up to the bucket's size.
func (b *bucket) refill(now time.Time) {
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(b.limit, b.tokens+elapsed*b.rate)
	}
	b.last = now
}

// result describes the bucket's current state.
func (b *bucket) result(limit int, allowed bool) Result {
	return newResult(limit, b.rate, b.tokens, allowed)
}

// newResult describes a bucket of size limit, refilling at rate tokens per
// second, that holds tokens now. Memory and Redis both use it, so they
// answer with exactly the same numbers.
func newResult(limit int, rate, tokens float64, allowed bool) Result {
	r := Result{
		Allowed:   allowed,
		Limit:     limit,
		Remaining: int(tokens), // whole tokens only
		Reset:     seconds((float64(limit) - tokens) / rate),
	}
	if !allowed {
		r.RetryAfter = seconds((1 - tokens) / rate)
	}
	return r
}

// makeRoom removes a bucket if the table is full. Callers hold m.mu.
func (m *Memory) makeRoom() {
	if len(m.buckets) < m.maxKeys {
		return
	}
	// Go visits map entries in an unpredictable order, which gives a cheap
	// random sample.
	var oldestKey string
	var oldest time.Time
	seen := 0
	for k, b := range m.buckets {
		if seen == 0 || b.last.Before(oldest) {
			oldestKey, oldest = k, b.last
		}
		seen++
		if seen == evictionSample {
			break
		}
	}
	delete(m.buckets, oldestKey)
}

// RunCleanup removes buckets that have refilled completely, every interval,
// until ctx is cancelled. Run it in its own goroutine:
//
//	go limiter.RunCleanup(ctx, time.Minute)
func (m *Memory) RunCleanup(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.cleanup()
		}
	}
}

// cleanup removes every bucket that would be full by now. Removing it
// changes nothing: a missing key starts with a full bucket anyway.
func (m *Memory) cleanup() {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, b := range m.buckets {
		missing := b.limit - b.tokens
		if now.Sub(b.last).Seconds()*b.rate >= missing {
			delete(m.buckets, k)
		}
	}
}

// Len returns how many buckets are stored. Mainly for tests and metrics.
func (m *Memory) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.buckets)
}

// seconds converts a number of seconds to a Duration.
func seconds(s float64) time.Duration {
	if s <= 0 {
		return 0
	}
	return time.Duration(s * float64(time.Second))
}
