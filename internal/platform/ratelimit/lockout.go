package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// minLockoutWindow is the shortest window a LockoutRule may have. Redis
// counts windows in whole milliseconds, and a window that rounds down to 0
// would make PEXPIRE delete the key at once: the lockout would silently be
// off. A second is far below any useful lockout anyway.
const minLockoutWindow = time.Second

// LockoutRule is a fixed-window attempt counter: Failures attempts for a
// key within Window lock the key until the window ends. The window starts
// at the first attempt and doesn't move, so a lockout ends at a known time
// ("locked until 12:15").
//
// Unlike a token bucket (Limiter), which refills slowly and so throttles
// (one more guess every few minutes), it locks completely, then forgets
// (decided 2026-11-22: the login lockout).
type LockoutRule struct {
	// Name identifies the rule. It prefixes every key, and appears in logs.
	Name     string
	Failures int           // attempts that lock the key
	Window   time.Duration // how long a lockout lasts, counted from the first attempt
}

// Validate reports whether the rule can be counted: a name, at least 1
// failure, and a window of at least a second. Every Lockout method checks
// it too; callers check it once at startup, so a bad policy fails there
// instead of on every login.
func (r LockoutRule) Validate() error { return r.validate() }

func (r LockoutRule) validate() error {
	if r.Name == "" {
		return errors.New("lockout rule has no name")
	}
	if r.Failures < 1 || r.Window < minLockoutWindow {
		return fmt.Errorf("lockout rule %q needs at least 1 failure and a window of at least %s, got %d in %s",
			r.Name, minLockoutWindow, r.Failures, r.Window)
	}
	return nil
}

// Attempt is what Lockout.Attempt reports: how many attempts the key's
// current window holds, this one included, and when that window ends.
type Attempt struct {
	Count   int
	ResetIn time.Duration
}

// Locked reports whether this attempt is over the rule's limit: the key was
// already locked before it, so it must be refused without doing the work.
func (a Attempt) Locked(rule LockoutRule) bool { return a.Count > rule.Failures }

// Last reports whether this attempt is the last one the rule allows: if it
// fails, the key is locked from now on.
func (a Attempt) Last(rule LockoutRule) bool { return a.Count == rule.Failures }

// Exhausted reports, for what Lockout.Peek returned, whether the key has
// no attempts left: the next Attempt would be Locked.
func (a Attempt) Exhausted(rule LockoutRule) bool { return a.Count >= rule.Failures }

// Lockout counts attempts by key. Keys are scoped to the rule, so callers
// pass only their own part, e.g. "<email HMAC>:<ip key>".
//
// Attempts are counted before the work, in one atomic step, never after
// it: otherwise every request in flight would pass a "locked?" check while
// the count was still low, and a burst of parallel guesses would all be
// checked (found in review, 2026-11-24). The pattern:
//
//	Attempt → if Locked, refuse at once, without doing the expensive work.
//	Do the work. On success, Reset. If the work couldn't be done at all
//	(the server was busy), Refund, so the attempt doesn't count.
//
// Implementations: MemoryLockout (this process only), RedisLockout (shared
// by every API instance), and LockoutFallback (Redis, or memory while
// Redis is unavailable).
type Lockout interface {
	// Attempt counts one attempt for key, opening a window at the first.
	Attempt(ctx context.Context, rule LockoutRule, key string) (Attempt, error)
	// Peek reports key's current window without counting anything, and
	// never creates a key: a key without a window gives a zero Attempt.
	// It is only a fast "already locked?" check before costly work that
	// may not need counting at all (the login checks it before the account
	// lookup, decided 2026-11-27, after review); it is no substitute for
	// Attempt, which alone counts atomically.
	Peek(ctx context.Context, rule LockoutRule, key string) (Attempt, error)
	// Refund takes back one attempt that did no work. It never goes below
	// zero, and never moves the current window's end. A refund that brings
	// the count to zero deletes the key (decided 2026-11-27, after review):
	// an empty count must not occupy memory for a whole window, which for
	// the login challenge ceiling is a day. The next attempt then opens a
	// new window, which only ever starts later.
	//
	// It takes back from whatever window is current when it runs, which
	// isn't always the attempt's own: a refund that arrives after its
	// window ended comes out of the next one, so that window allows one
	// more. Accepted (decided 2026-11-25): it only moves the ended window's
	// unused allowance into the next, so over N windows at most 5N attempts
	// are still checked, and any fixed window already allows a similar
	// burst at its edge. Tagging each attempt with its window would fix it,
	// for no real gain.
	Refund(ctx context.Context, rule LockoutRule, key string) error
	// Reset forgets key's attempts.
	Reset(ctx context.Context, rule LockoutRule, key string) error
}

// MemoryLockout is a Lockout in this process's memory, safe for concurrent
// use. Counts are per process, like Memory's buckets. Memory use is bounded
// two ways: windows that have ended are removed by RunCleanup, and the
// table never holds more than maxKeys windows. When it is full, a
// NewMemoryLockout drops the window that ends soonest among a few sampled,
// like Memory's buckets; a NewMemoryCeiling drops the one with the fewest
// attempts instead (see there).
type MemoryLockout struct {
	mu         sync.Mutex
	windows    map[string]*attemptWindow
	maxKeys    int
	keepCounts bool             // evict by fewest attempts (NewMemoryCeiling)
	now        func() time.Time // replaced in tests
}

// attemptWindow is one key's attempts since its window opened.
type attemptWindow struct {
	attempts int
	failures int // the rule's Failures when the window opened
	ends     time.Time
}

// NewMemoryLockout returns an empty lockout holding at most maxKeys keys.
// Start RunCleanup alongside it.
func NewMemoryLockout(maxKeys int) *MemoryLockout {
	return &MemoryLockout{windows: map[string]*attemptWindow{}, maxKeys: max(maxKeys, 1), now: time.Now}
}

// NewMemoryCeiling returns an empty lockout holding at most maxKeys keys,
// for counts that must not be evicted at their limit: the login challenge
// ceiling (24 hours), the password-change limit (1 hour) and the
// current-password lockout (15 minutes). When it is full, it drops the
// window with the fewest attempts among a few sampled, and never one at or
// over its rule's Failures (decided 2026-11-27, after review): a count that
// reached the ceiling is the one protecting an account under attack. If every
// window sampled is at the ceiling, the new key isn't stored: its attempt
// is reported as a first one, so that key isn't counted while the table is
// full of accounts under attack. Start RunCleanup alongside it.
func NewMemoryCeiling(maxKeys int) *MemoryLockout {
	m := NewMemoryLockout(maxKeys)
	m.keepCounts = true
	return m
}

// Attempt counts one attempt, opening a window at the first one.
func (m *MemoryLockout) Attempt(_ context.Context, rule LockoutRule, key string) (Attempt, error) {
	if err := rule.validate(); err != nil {
		return Attempt{}, err
	}
	now := m.now()
	k := rule.Name + ":" + key
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.windows[k]
	if w == nil || !now.Before(w.ends) {
		if w == nil && len(m.windows) >= m.maxKeys && !m.evictOne(now) {
			return Attempt{Count: 1, ResetIn: rule.Window}, nil // full of counts to keep: not stored
		}
		w = &attemptWindow{failures: rule.Failures, ends: now.Add(rule.Window)}
		m.windows[k] = w
	}
	w.attempts++
	return Attempt{Count: w.attempts, ResetIn: w.ends.Sub(now)}, nil
}

// Peek reports key's current window, without counting or storing anything.
func (m *MemoryLockout) Peek(_ context.Context, rule LockoutRule, key string) (Attempt, error) {
	if err := rule.validate(); err != nil {
		return Attempt{}, err
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if w := m.windows[rule.Name+":"+key]; w != nil && now.Before(w.ends) {
		return Attempt{Count: w.attempts, ResetIn: w.ends.Sub(now)}, nil
	}
	return Attempt{}, nil
}

// Refund takes back one attempt of key's current window, if it has any
// (the current window, not necessarily the attempt's: see Lockout.Refund),
// and deletes the key when that leaves none.
func (m *MemoryLockout) Refund(_ context.Context, rule LockoutRule, key string) error {
	if err := rule.validate(); err != nil {
		return err
	}
	now := m.now()
	k := rule.Name + ":" + key
	m.mu.Lock()
	defer m.mu.Unlock()
	if w := m.windows[k]; w != nil && now.Before(w.ends) && w.attempts > 0 {
		if w.attempts--; w.attempts == 0 {
			delete(m.windows, k)
		}
	}
	return nil
}

// Reset forgets key's attempts.
func (m *MemoryLockout) Reset(_ context.Context, rule LockoutRule, key string) error {
	if err := rule.validate(); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.windows, rule.Name+":"+key)
	m.mu.Unlock()
	return nil
}

// evictOne drops one window among a few sampled (map order is random),
// keeping the table bounded: the one that ends soonest, or with keepCounts
// a window that has ended if one is sampled (decided 2026-11-27, after
// review: an ended count protects nobody, even at the ceiling, and
// RunCleanup may not have removed it yet), else the one with the fewest
// attempts that is under its rule's Failures. It reports whether it
// dropped one (with keepCounts, every window sampled may be live at the
// ceiling). Called with mu held.
func (m *MemoryLockout) evictOne(now time.Time) bool {
	var victim string
	var best *attemptWindow
	seen := 0
	for k, w := range m.windows {
		switch {
		case m.keepCounts && !now.Before(w.ends):
			delete(m.windows, k) // ended: no count to keep
			return true
		case m.keepCounts && w.attempts >= w.failures:
			// live at the ceiling: kept
		case best == nil,
			m.keepCounts && w.attempts < best.attempts,
			!m.keepCounts && w.ends.Before(best.ends):
			victim, best = k, w
		}
		if seen++; seen == evictionSample {
			break
		}
	}
	if best == nil {
		return false
	}
	delete(m.windows, victim)
	return true
}

// RunCleanup removes ended windows every interval, until ctx is cancelled.
func (m *MemoryLockout) RunCleanup(ctx context.Context, interval time.Duration) {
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

func (m *MemoryLockout) cleanup() {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, w := range m.windows {
		if !now.Before(w.ends) {
			delete(m.windows, k)
		}
	}
}

// Len returns how many windows are stored. Mainly for tests.
func (m *MemoryLockout) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.windows)
}
