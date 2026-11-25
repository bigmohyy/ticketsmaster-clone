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
	// Refund takes back one attempt that did no work. It never goes below
	// zero, and never moves the current window's end.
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
// table never holds more than maxKeys windows (when it is full, the window
// that ends soonest among a few sampled is dropped, like Memory's buckets).
type MemoryLockout struct {
	mu      sync.Mutex
	windows map[string]*attemptWindow
	maxKeys int
	now     func() time.Time // replaced in tests
}

// attemptWindow is one key's attempts since its window opened.
type attemptWindow struct {
	attempts int
	ends     time.Time
}

// NewMemoryLockout returns an empty lockout holding at most maxKeys keys.
// Start RunCleanup alongside it.
func NewMemoryLockout(maxKeys int) *MemoryLockout {
	return &MemoryLockout{windows: map[string]*attemptWindow{}, maxKeys: max(maxKeys, 1), now: time.Now}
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
		if w == nil && len(m.windows) >= m.maxKeys {
			m.evictOne()
		}
		w = &attemptWindow{ends: now.Add(rule.Window)}
		m.windows[k] = w
	}
	w.attempts++
	return Attempt{Count: w.attempts, ResetIn: w.ends.Sub(now)}, nil
}

// Refund takes back one attempt of key's current window, if it has any
// (the current window, not necessarily the attempt's: see Lockout.Refund).
func (m *MemoryLockout) Refund(_ context.Context, rule LockoutRule, key string) error {
	if err := rule.validate(); err != nil {
		return err
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if w := m.windows[rule.Name+":"+key]; w != nil && now.Before(w.ends) && w.attempts > 0 {
		w.attempts--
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

// evictOne drops the window that ends soonest among a few sampled (map
// order is random), keeping the table bounded. Called with mu held.
func (m *MemoryLockout) evictOne() {
	var victim string
	var soonest time.Time
	seen := 0
	for k, w := range m.windows {
		if victim == "" || w.ends.Before(soonest) {
			victim, soonest = k, w.ends
		}
		if seen++; seen == evictionSample {
			break
		}
	}
	delete(m.windows, victim)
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
