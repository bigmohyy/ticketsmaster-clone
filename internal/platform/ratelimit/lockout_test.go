package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// loginRule is the agreed login lockout: 5 attempts in 15 minutes.
var loginRule = LockoutRule{Name: "test_login_fail", Failures: 5, Window: 15 * time.Minute}

func newTestMemoryLockout() (*MemoryLockout, *fakeClock) {
	clock := &fakeClock{t: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}
	l := NewMemoryLockout(100)
	l.now = clock.now
	return l, clock
}

// The rule as agreed: attempts 1 to 5 are allowed (the 5th is the last),
// the 6th is locked, until 15 minutes after the first attempt; then the
// key starts over.
func TestMemoryLockoutCountsAttemptsInAFixedWindow(t *testing.T) {
	l, clock := newTestMemoryLockout()

	for i := 1; i <= 5; i++ {
		a, err := l.Attempt(ctx, loginRule, "k")
		if err != nil || a.Count != i || a.Locked(loginRule) || a.Last(loginRule) != (i == 5) {
			t.Fatalf("attempt %d: %+v, %v", i, a, err)
		}
		clock.advance(time.Minute)
	}
	// Five minutes after the first attempt, the sixth is locked for the 10
	// minutes left of the window.
	if a, _ := l.Attempt(ctx, loginRule, "k"); !a.Locked(loginRule) || a.ResetIn != 10*time.Minute {
		t.Fatalf("6th attempt: %+v, want locked with 10m left (the window started at the first attempt)", a)
	}

	clock.advance(10 * time.Minute) // the window ends
	if a, _ := l.Attempt(ctx, loginRule, "k"); a.Count != 1 || a.ResetIn != loginRule.Window {
		t.Errorf("first attempt of a new window: %+v, want count 1 and a full window", a)
	}
}

// A refund takes back one attempt, never goes below zero, never moves the
// window's end, and does nothing to a key without one.
func TestMemoryLockoutRefund(t *testing.T) {
	l, clock := newTestMemoryLockout()
	_, _ = l.Attempt(ctx, loginRule, "k")
	_, _ = l.Attempt(ctx, loginRule, "k")
	clock.advance(time.Minute)

	_ = l.Refund(ctx, loginRule, "k")
	if a, _ := l.Attempt(ctx, loginRule, "k"); a.Count != 2 || a.ResetIn != 14*time.Minute {
		t.Errorf("after a refund: %+v, want count 2 in the same window (14m left)", a)
	}
	for range 5 {
		_ = l.Refund(ctx, loginRule, "k")
	}
	if a, _ := l.Attempt(ctx, loginRule, "k"); a.Count != 1 {
		t.Errorf("after refunding more than counted: count %d, want 1 (never below zero)", a.Count)
	}
	_ = l.Refund(ctx, loginRule, "never-attempted")
	if l.Len() != 1 {
		t.Errorf("%d windows, want 1: a refund must not create a key", l.Len())
	}
}

// A successful login forgets the attempts: the next ones start a new count.
func TestLockoutResetForgetsTheAttempts(t *testing.T) {
	l, _ := newTestMemoryLockout()
	for range 6 {
		_, _ = l.Attempt(ctx, loginRule, "k")
	}
	if err := l.Reset(ctx, loginRule, "k"); err != nil {
		t.Fatal(err)
	}
	if a, _ := l.Attempt(ctx, loginRule, "k"); a.Count != 1 {
		t.Errorf("after Reset: count %d, want 1", a.Count)
	}
}

// Keys are separate per rule and per key: one email + IP being locked
// says nothing about another.
func TestLockoutKeysAreSeparate(t *testing.T) {
	l, _ := newTestMemoryLockout()
	other := LockoutRule{Name: "other_rule", Failures: 5, Window: time.Minute}
	for range 6 {
		_, _ = l.Attempt(ctx, loginRule, "a")
	}
	for name, attempt := range map[string]func() (Attempt, error){
		"another key":  func() (Attempt, error) { return l.Attempt(ctx, loginRule, "b") },
		"another rule": func() (Attempt, error) { return l.Attempt(ctx, other, "a") },
	} {
		if a, _ := attempt(); a.Count != 1 {
			t.Errorf("%s: count %d, want 1", name, a.Count)
		}
	}
}

// A window under a second is refused: Redis would round it down to 0 ms,
// and PEXPIRE 0 deletes the key, silently switching the lockout off.
func TestLockoutRejectsAnInvalidRule(t *testing.T) {
	l, _ := newTestMemoryLockout()
	for _, rule := range []LockoutRule{
		{Name: "", Failures: 5, Window: time.Minute},
		{Name: "x", Window: time.Minute},
		{Name: "x", Failures: 5},
		{Name: "x", Failures: 5, Window: 999 * time.Microsecond},
		{Name: "x", Failures: 5, Window: 999 * time.Millisecond},
	} {
		if _, err := l.Attempt(ctx, rule, "k"); err == nil {
			t.Errorf("Attempt with %+v: no error", rule)
		}
		if err := l.Refund(ctx, rule, "k"); err == nil {
			t.Errorf("Refund with %+v: no error", rule)
		}
	}
}

// The table stays bounded, and cleanup removes ended windows.
func TestMemoryLockoutStaysBounded(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	l := NewMemoryLockout(10)
	l.now = clock.now
	for i := range 50 {
		_, _ = l.Attempt(ctx, loginRule, strconv.Itoa(i))
	}
	if n := l.Len(); n > 10 {
		t.Errorf("%d windows stored, want at most 10", n)
	}
	clock.advance(loginRule.Window)
	l.cleanup()
	if n := l.Len(); n != 0 {
		t.Errorf("%d windows after cleanup, want 0", n)
	}
}

// Peek reports the current window without counting, and never stores a
// key: not for an unknown key, and not for one whose window ended.
func TestMemoryLockoutPeek(t *testing.T) {
	l, clock := newTestMemoryLockout()
	if a, err := l.Peek(ctx, loginRule, "k"); err != nil || a != (Attempt{}) || l.Len() != 0 {
		t.Fatalf("Peek of an unknown key = %+v, %v with %d windows; want a zero Attempt and no window", a, err, l.Len())
	}
	for range 5 {
		_, _ = l.Attempt(ctx, loginRule, "k")
	}
	for range 3 { // peeking twice counts nothing
		if a, _ := l.Peek(ctx, loginRule, "k"); a.Count != 5 || a.ResetIn != 15*time.Minute || !a.Exhausted(loginRule) {
			t.Fatalf("Peek after 5 attempts = %+v, want count 5, 15m left, exhausted", a)
		}
	}
	clock.advance(15 * time.Minute)
	if a, _ := l.Peek(ctx, loginRule, "k"); a != (Attempt{}) {
		t.Errorf("Peek after the window ended = %+v, want a zero Attempt", a)
	}
	if a, _ := l.Attempt(ctx, loginRule, "k"); a.Count != 1 {
		t.Errorf("the attempt after the peeks: count %d, want 1 (peeks count nothing)", a.Count)
	}
}

// A refund that brings a count to zero deletes the key (decided
// 2026-11-27, after review): an empty count must not occupy the table for
// its whole window.
func TestMemoryLockoutRefundToZeroDeletesTheKey(t *testing.T) {
	l, _ := newTestMemoryLockout()
	_, _ = l.Attempt(ctx, loginRule, "k")
	_, _ = l.Attempt(ctx, loginRule, "k")
	_ = l.Refund(ctx, loginRule, "k")
	if l.Len() != 1 {
		t.Fatalf("%d windows after refunding 1 of 2 attempts, want 1", l.Len())
	}
	_ = l.Refund(ctx, loginRule, "k")
	if l.Len() != 0 {
		t.Errorf("%d windows after refunding the last attempt, want 0", l.Len())
	}
}

// A full ceiling table drops an ended window first, even one that was at
// the ceiling (decided 2026-11-27, after review): only live counts protect
// an account.
func TestMemoryCeilingEvictsEndedWindowsFirst(t *testing.T) {
	rule := LockoutRule{Name: "ceiling", Failures: 3, Window: time.Hour}
	l, clock := newTestMemoryLockout()
	l.keepCounts, l.maxKeys = true, 2
	for _, k := range []string{"a", "b"} {
		for range 3 {
			_, _ = l.Attempt(ctx, rule, k)
		}
	}
	clock.advance(time.Hour) // both ended, at the ceiling, not cleaned up yet
	if a, _ := l.Attempt(ctx, rule, "new"); a.Count != 1 {
		t.Fatalf("new key: %+v", a)
	}
	if a, _ := l.Attempt(ctx, rule, "new"); a.Count != 2 {
		t.Errorf("second attempt for the new key: count %d, want 2 (it was stored over an ended window)", a.Count)
	}
	if l.Len() != 2 {
		t.Errorf("%d windows, want 2", l.Len())
	}
}

// A full ceiling table drops the window with the fewest attempts, and
// never one at or over its rule's Failures (decided 2026-11-27, after
// review): a flood of other keys can't wipe the count of an account under
// attack. When every window is at the ceiling, a new key isn't stored.
func TestMemoryCeilingKeepsCountsAtTheCeiling(t *testing.T) {
	rule := LockoutRule{Name: "ceiling", Failures: 3, Window: 24 * time.Hour}
	l := NewMemoryCeiling(10)
	for range 3 {
		_, _ = l.Attempt(ctx, rule, "victim") // opened first: it ends soonest
	}
	for i := range 200 {
		_, _ = l.Attempt(ctx, rule, "flood"+strconv.Itoa(i))
	}
	if n := l.Len(); n > 10 {
		t.Fatalf("%d windows stored, want at most 10", n)
	}
	if a, _ := l.Attempt(ctx, rule, "victim"); !a.Locked(rule) {
		t.Errorf("the victim's next attempt: count %d, want 4 (its count survived the flood)", a.Count)
	}

	full := NewMemoryCeiling(2)
	for _, k := range []string{"a", "b"} {
		for range 3 {
			_, _ = full.Attempt(ctx, rule, k)
		}
	}
	if a, _ := full.Attempt(ctx, rule, "c"); a.Count != 1 || full.Len() != 2 {
		t.Errorf("a new key in a table full of ceilings: count %d, %d windows; want 1, not stored (2)", a.Count, full.Len())
	}
	if a, _ := full.Attempt(ctx, rule, "a"); !a.Locked(rule) {
		t.Errorf("a: count %d, want 4 (kept)", a.Count)
	}
}

// Concurrent attempts for one key each get their own count: exactly one
// sees each of 1..100. Run with -race.
func TestMemoryLockoutUnderConcurrency(t *testing.T) {
	l, _ := newTestMemoryLockout()
	var seen [101]atomic.Int32
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if a, err := l.Attempt(ctx, loginRule, "k"); err == nil && a.Count >= 1 && a.Count <= 100 {
				seen[a.Count].Add(1)
			}
		})
	}
	wg.Wait()
	for n := 1; n <= 100; n++ {
		if got := seen[n].Load(); got != 1 {
			t.Fatalf("count %d seen %d times, want exactly once", n, got)
		}
	}
}

// ---- Redis (skipped without RATE_LIMIT_REDIS_URL, like redis_test.go) ----

// uniqueLockoutRule returns a rule no other run uses; its keys are deleted
// when the test ends.
func uniqueLockoutRule(t *testing.T, r *Redis, failures int, window time.Duration) LockoutRule {
	rule := LockoutRule{Name: "test_" + t.Name() + "_" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36), Failures: failures, Window: window}
	t.Cleanup(func() {
		keys, err := r.client.Keys(context.Background(), "ratelimit:"+rule.Name+":*").Result()
		if err == nil && len(keys) > 0 {
			r.client.Del(context.Background(), keys...)
		}
	})
	return rule
}

func newTestRedisLockout(t *testing.T) (*RedisLockout, *Redis) {
	limiter, _ := newTestRedis(t) // skips without RATE_LIMIT_REDIS_URL
	l := NewRedisLockout(limiter.client, WithCallTimeout(testCallTimeout))
	if err := l.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return l, limiter
}

// Redis behaves like memory: 5 attempts allowed, the 6th locked for the
// rest of the window, a refund takes one back, and Reset forgets.
func TestRedisLockoutCountsAttempts(t *testing.T) {
	l, r := newTestRedisLockout(t)
	rule := uniqueLockoutRule(t, r, 5, time.Minute)

	for i := 1; i <= 5; i++ {
		if a, err := l.Attempt(ctx, rule, "k"); err != nil || a.Count != i || a.ResetIn <= 0 || a.ResetIn > time.Minute {
			t.Fatalf("attempt %d: %+v, %v", i, a, err)
		}
	}
	if a, _ := l.Attempt(ctx, rule, "k"); !a.Locked(rule) {
		t.Fatalf("6th attempt: %+v, want locked", a)
	}

	if err := l.Refund(ctx, rule, "k"); err != nil {
		t.Fatal(err)
	}
	if a, _ := l.Attempt(ctx, rule, "k"); a.Count != 6 {
		t.Errorf("after a refund: count %d, want 6 (6 counted, 1 refunded, 1 more)", a.Count)
	}

	if err := l.Reset(ctx, rule, "k"); err != nil {
		t.Fatal(err)
	}
	if a, _ := l.Attempt(ctx, rule, "k"); a.Count != 1 {
		t.Errorf("after Reset: count %d, want 1", a.Count)
	}
}

// A refund keeps the expiry, and never creates a key or goes negative.
func TestRedisLockoutRefund(t *testing.T) {
	l, r := newTestRedisLockout(t)
	rule := uniqueLockoutRule(t, r, 5, time.Minute)
	key := lockoutKey(rule, "k")

	if err := l.Refund(ctx, rule, "k"); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.client.Exists(ctx, key).Result(); n != 0 {
		t.Error("a refund created the key")
	}
	_, _ = l.Attempt(ctx, rule, "k")
	_, _ = l.Attempt(ctx, rule, "k")
	_ = l.Refund(ctx, rule, "k")
	if got, _ := r.client.Get(ctx, key).Int(); got != 1 {
		t.Errorf("count %d after 2 attempts and a refund, want 1", got)
	}
	if ttl, _ := r.client.PTTL(ctx, key).Result(); ttl <= 0 {
		t.Errorf("TTL %s after a refund, want the window's expiry kept", ttl)
	}
	// The refund to zero deletes the key (decided 2026-11-27): no empty
	// count waiting out its window. More refunds create nothing.
	_ = l.Refund(ctx, rule, "k")
	_ = l.Refund(ctx, rule, "k")
	if n, _ := r.client.Exists(ctx, key).Result(); n != 0 {
		t.Error("the key is still there after refunding its last attempt")
	}
}

// Peek on Redis: reads the count and the time left, and never creates a
// key.
func TestRedisLockoutPeek(t *testing.T) {
	l, r := newTestRedisLockout(t)
	rule := uniqueLockoutRule(t, r, 5, time.Minute)
	key := lockoutKey(rule, "k")

	if a, err := l.Peek(ctx, rule, "k"); err != nil || a != (Attempt{}) {
		t.Fatalf("Peek of an unknown key = %+v, %v; want a zero Attempt", a, err)
	}
	if n, _ := r.client.Exists(ctx, key).Result(); n != 0 {
		t.Fatal("Peek created the key")
	}
	for range 5 {
		_, _ = l.Attempt(ctx, rule, "k")
	}
	for range 3 {
		if a, err := l.Peek(ctx, rule, "k"); err != nil || a.Count != 5 || a.ResetIn <= 0 || a.ResetIn > time.Minute || !a.Exhausted(rule) {
			t.Fatalf("Peek after 5 attempts = %+v, %v; want count 5 within the minute, exhausted", a, err)
		}
	}
	if got, _ := r.client.Get(ctx, key).Int(); got != 5 {
		t.Errorf("count %d after 5 attempts and 3 peeks, want 5", got)
	}
}

// The window doesn't move: later attempts keep the first one's expiry.
// And a key that lost its expiry is given one, never locked forever.
func TestRedisLockoutWindowIsFixed(t *testing.T) {
	l, r := newTestRedisLockout(t)
	rule := uniqueLockoutRule(t, r, 5, time.Minute)
	key := lockoutKey(rule, "k")

	_, _ = l.Attempt(ctx, rule, "k")
	first, _ := r.client.PTTL(ctx, key).Result()
	time.Sleep(20 * time.Millisecond)
	_, _ = l.Attempt(ctx, rule, "k")
	second, _ := r.client.PTTL(ctx, key).Result()
	if second >= first {
		t.Errorf("expiry moved: %s then %s, want it to keep counting down", first, second)
	}

	r.client.Persist(ctx, key) // the expiry is lost somehow
	_, _ = l.Attempt(ctx, rule, "k")
	if healed, _ := r.client.PTTL(ctx, key).Result(); healed <= 0 {
		t.Errorf("TTL after an attempt on a key without expiry: %s, want a new window", healed)
	}
}

// Every concurrent attempt is counted exactly once (the script is atomic):
// with 5 allowed, exactly the attempts from the 6th on are locked. This is
// the review's burst: 30 parallel guesses, of which only 5 may go on to a
// password check.
func TestRedisLockoutCountsConcurrentAttempts(t *testing.T) {
	l, r := newTestRedisLockout(t)
	rule := uniqueLockoutRule(t, r, 5, time.Minute)
	var warm sync.WaitGroup
	for range 30 {
		warm.Go(func() { _ = r.client.Ping(ctx).Err() })
	}
	warm.Wait()

	var allowed, failed atomic.Int64
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			a, err := l.Attempt(ctx, rule, "k")
			switch {
			case err != nil:
				failed.Add(1) // a timeout under heavy load, like redis_test.go
			case !a.Locked(rule):
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if n, f := allowed.Load(), failed.Load(); n > 5 || n+f < 5 {
		t.Errorf("%d attempts allowed (%d timed out), want exactly 5 of 30", n, f)
	}
}

// ---- Fallback ----

// brokenLockout fails with err while it is set, else answers like inner.
type brokenLockout struct {
	mu    sync.Mutex
	err   error
	calls int
	inner *MemoryLockout
}

func (b *brokenLockout) setErr(err error) { b.mu.Lock(); b.err = err; b.mu.Unlock() }

func (b *brokenLockout) fail() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	return b.err
}

func (b *brokenLockout) Attempt(ctx context.Context, rule LockoutRule, key string) (Attempt, error) {
	if err := b.fail(); err != nil {
		return Attempt{}, err
	}
	return b.inner.Attempt(ctx, rule, key)
}

func (b *brokenLockout) Peek(ctx context.Context, rule LockoutRule, key string) (Attempt, error) {
	if err := b.fail(); err != nil {
		return Attempt{}, err
	}
	return b.inner.Peek(ctx, rule, key)
}

func (b *brokenLockout) Refund(ctx context.Context, rule LockoutRule, key string) error {
	if err := b.fail(); err != nil {
		return err
	}
	return b.inner.Refund(ctx, rule, key)
}

func (b *brokenLockout) Reset(ctx context.Context, rule LockoutRule, key string) error {
	if err := b.fail(); err != nil {
		return err
	}
	return b.inner.Reset(ctx, rule, key)
}

func newTestLockoutFallback() (*LockoutFallback, *brokenLockout, *MemoryLockout) {
	primary := &brokenLockout{inner: NewMemoryLockout(100)}
	backup := NewMemoryLockout(100)
	return NewLockoutFallback(primary, backup), primary, backup
}

// Redis down: the lockout keeps working, in memory. Logins are neither
// refused nor left unlimited.
func TestLockoutFallbackKeepsCountingWhenRedisFails(t *testing.T) {
	f, primary, backup := newTestLockoutFallback()
	primary.setErr(errors.New("redis: connection refused"))

	for i := 1; i <= 6; i++ {
		a, err := f.Attempt(ctx, loginRule, "k")
		if err != nil {
			t.Fatalf("attempt %d: %v; a broken Redis must never become an error", i, err)
		}
		if a.Locked(loginRule) != (i == 6) {
			t.Errorf("attempt %d: %+v", i, a)
		}
	}
	if err := f.Refund(ctx, loginRule, "k"); err != nil {
		t.Errorf("Refund: %v", err)
	}
	if a, _ := backup.Peek(ctx, loginRule, "k"); a.Count != 5 {
		t.Errorf("memory holds %d attempts after 6 and a refund, want 5 (refunded in memory)", a.Count)
	}
	if primary.calls != 1 {
		t.Errorf("Redis called %d times during the cool-down, want 1", primary.calls)
	}
}

// Peek follows the fallback too: during an outage it reads memory, and an
// error from Redis is never returned.
func TestLockoutFallbackPeek(t *testing.T) {
	f, primary, backup := newTestLockoutFallback()
	primary.setErr(errors.New("redis: connection refused"))
	_, _ = f.Attempt(ctx, loginRule, "k") // counted in memory
	a, err := f.Peek(ctx, loginRule, "k")
	if err != nil || a.Count != 1 {
		t.Errorf("Peek during the outage = %+v, %v; want memory's count 1", a, err)
	}
	if backup.Len() != 1 {
		t.Errorf("%d windows in memory, want 1 (the peek stores none)", backup.Len())
	}
}

// A timeout is an outage too: Redis may have counted the attempt before
// its answer was lost, and memory counts it as well (two stores, so never
// twice in one). The answer comes from memory, and Redis is left alone.
func TestLockoutFallbackTimeoutIsAnOutage(t *testing.T) {
	f, primary, backup := newTestLockoutFallback()
	primary.setErr(fmt.Errorf("lockout: %w", context.DeadlineExceeded)) // Redis's own deadline; the request's ctx is fine

	a, err := f.Attempt(ctx, loginRule, "k")
	if err != nil || a.Count != 1 {
		t.Fatalf("Attempt after a Redis timeout: %+v, %v; want counted in memory", a, err)
	}
	if backup.Len() != 1 {
		t.Errorf("memory holds %d keys, want the attempt counted there", backup.Len())
	}
	_, _ = f.Attempt(ctx, loginRule, "k")
	if primary.calls != 1 {
		t.Errorf("Redis called %d times after a timeout, want 1 (the cool-down)", primary.calls)
	}
}

// A successful login clears the attempts in both stores, Redis included,
// even during a cool-down; an error from either is reported.
func TestLockoutFallbackResetClearsBoth(t *testing.T) {
	f, primary, backup := newTestLockoutFallback()
	primary.setErr(errors.New("down"))
	_, _ = f.Attempt(ctx, loginRule, "k") // counted in memory
	primary.setErr(nil)
	_, _ = primary.inner.Attempt(ctx, loginRule, "k") // and in "Redis"

	if err := f.Reset(ctx, loginRule, "k"); err != nil {
		t.Fatal(err)
	}
	if primary.inner.Len() != 0 || backup.Len() != 0 {
		t.Errorf("left %d in Redis, %d in memory; want both cleared", primary.inner.Len(), backup.Len())
	}

	down := errors.New("still down")
	primary.setErr(down)
	if err := f.Reset(ctx, loginRule, "k"); !errors.Is(err, down) {
		t.Errorf("Reset with Redis down: %v, want its error", err)
	}
}

// A cancelled request isn't a Redis outage; an invalid rule is a bug.
func TestLockoutFallbackIgnoresCancellationAndBadRules(t *testing.T) {
	f, primary, _ := newTestLockoutFallback()

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	primary.setErr(fmt.Errorf("lockout: %w", context.Canceled))
	if _, err := f.Attempt(cancelled, loginRule, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	primary.setErr(nil)
	_, _ = f.Attempt(ctx, loginRule, "k")
	if primary.calls != 2 {
		t.Errorf("Redis called %d times, want 2: a cancelled request must not switch to memory", primary.calls)
	}

	if _, err := f.Attempt(ctx, LockoutRule{Name: "bad"}, "k"); err == nil {
		t.Error("an invalid rule gave no error")
	}
}

func TestLockoutFallbackCanStartUnavailable(t *testing.T) {
	f, primary, _ := newTestLockoutFallback()
	f.MarkUnavailable(ctx, errors.New("refused at startup"))
	_, _ = f.Attempt(ctx, loginRule, "k")
	if primary.calls != 0 {
		t.Errorf("Redis called %d times right after MarkUnavailable, want 0", primary.calls)
	}
}
