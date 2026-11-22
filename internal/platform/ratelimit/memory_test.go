package ratelimit

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

// fakeClock is a clock the test moves by hand. It is safe for concurrent
// use, so concurrency tests can move it while goroutines read it.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newTestMemory returns a limiter on a fake clock.
func newTestMemory(maxKeys int) (*Memory, *fakeClock) {
	clock := &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	m := NewMemory(maxKeys)
	m.now = clock.now
	return m, clock
}

// 10 per 10 seconds: one token refills every second.
var tenPer10s = Rule{Name: "test", Limit: 10, Per: 10 * time.Second}

func mustAllow(t *testing.T, m *Memory, rule Rule, key string) Result {
	t.Helper()
	r, err := m.Allow(ctx, rule, key)
	if err != nil {
		t.Fatalf("Allow: %v", err)
	}
	return r
}

func TestBurstUpToLimitThenRefused(t *testing.T) {
	m, _ := newTestMemory(100)

	for i := 1; i <= 10; i++ {
		r := mustAllow(t, m, tenPer10s, "a")
		if !r.Allowed {
			t.Fatalf("request %d refused, want the first 10 allowed", i)
		}
		if r.Remaining != 10-i {
			t.Errorf("request %d: Remaining = %d, want %d", i, r.Remaining, 10-i)
		}
	}

	r := mustAllow(t, m, tenPer10s, "a")
	if r.Allowed {
		t.Fatal("11th request allowed, want refused")
	}
	if r.RetryAfter != time.Second {
		t.Errorf("RetryAfter = %v, want 1s (one token per second)", r.RetryAfter)
	}
	if r.Reset != 10*time.Second {
		t.Errorf("Reset = %v, want 10s until full", r.Reset)
	}
}

func TestRefillsOverTime(t *testing.T) {
	m, clock := newTestMemory(100)
	for range 10 {
		mustAllow(t, m, tenPer10s, "a")
	}

	clock.advance(500 * time.Millisecond)
	if r := mustAllow(t, m, tenPer10s, "a"); r.Allowed {
		t.Error("half a token is not enough, want refused")
	}

	clock.advance(500 * time.Millisecond)
	if r := mustAllow(t, m, tenPer10s, "a"); !r.Allowed {
		t.Error("after 1s one token is back, want allowed")
	}

	clock.advance(time.Hour)
	r := mustAllow(t, m, tenPer10s, "a")
	if r.Remaining != 9 {
		t.Errorf("after a long pause Remaining = %d, want 9 (never more than the limit)", r.Remaining)
	}
}

func TestRefusedRequestsAreNotCounted(t *testing.T) {
	m, clock := newTestMemory(100)
	for range 10 {
		mustAllow(t, m, tenPer10s, "a")
	}
	// Hammering while empty must not push the next allowed time further out.
	for range 50 {
		mustAllow(t, m, tenPer10s, "a")
	}
	clock.advance(time.Second)
	if r := mustAllow(t, m, tenPer10s, "a"); !r.Allowed {
		t.Error("refused requests were counted: still blocked after 1s")
	}
}

func TestKeysAndRulesAreSeparate(t *testing.T) {
	m, _ := newTestMemory(100)
	other := Rule{Name: "other", Limit: 10, Per: 10 * time.Second}
	for range 10 {
		mustAllow(t, m, tenPer10s, "a")
	}

	if r := mustAllow(t, m, tenPer10s, "b"); !r.Allowed {
		t.Error("key b was blocked by key a")
	}
	if r := mustAllow(t, m, other, "a"); !r.Allowed {
		t.Error("rule other was blocked by rule test for the same key")
	}
}

func TestPeekDoesNotCount(t *testing.T) {
	m, _ := newTestMemory(100)
	for range 5 {
		r, err := m.Peek(ctx, tenPer10s, "a")
		if err != nil || !r.Allowed || r.Remaining != 10 {
			t.Fatalf("Peek = %+v, %v; want allowed with 10 remaining", r, err)
		}
	}
	if m.Len() != 0 {
		t.Errorf("Peek stored %d buckets, want 0", m.Len())
	}
}

func TestFailuresOnlyPattern(t *testing.T) {
	// Lockout-style use: Peek before, Allow on failure, Reset on success.
	m, _ := newTestMemory(100)
	rule := Rule{Name: "login", Limit: 3, Per: 15 * time.Minute}

	for range 3 {
		mustAllow(t, m, rule, "user@ip") // three failures
	}
	if r, _ := m.Peek(ctx, rule, "user@ip"); r.Allowed {
		t.Fatal("after 3 failures Peek allowed, want blocked")
	}

	if err := m.Reset(ctx, rule, "user@ip"); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.Peek(ctx, rule, "user@ip"); !r.Allowed || r.Remaining != 3 {
		t.Errorf("after Reset Peek = %+v, want a full bucket", r)
	}
}

func TestCleanupRemovesOnlyFullBuckets(t *testing.T) {
	m, clock := newTestMemory(100)
	mustAllow(t, m, tenPer10s, "light") // 1 token used: full again after 1s
	for range 10 {
		mustAllow(t, m, tenPer10s, "heavy") // empty: full again after 10s
	}

	clock.advance(2 * time.Second)
	m.cleanup()
	if m.Len() != 1 {
		t.Fatalf("after 2s Len = %d, want 1 (only heavy left)", m.Len())
	}

	clock.advance(10 * time.Second)
	m.cleanup()
	if m.Len() != 0 {
		t.Errorf("after 12s Len = %d, want 0", m.Len())
	}
}

func TestMaxKeysEvictsOldest(t *testing.T) {
	m, clock := newTestMemory(3)
	for _, k := range []string{"a", "b", "c"} {
		mustAllow(t, m, tenPer10s, k)
		clock.advance(time.Millisecond)
	}
	mustAllow(t, m, tenPer10s, "d")

	if m.Len() != 3 {
		t.Errorf("Len = %d, want at most 3", m.Len())
	}
	m.mu.Lock()
	_, aKept := m.buckets["test:a"]
	m.mu.Unlock()
	if aKept {
		t.Error("the least recently used bucket (a) should have been evicted")
	}
}

func TestInvalidRuleIsAnError(t *testing.T) {
	m, _ := newTestMemory(10)
	for _, rule := range []Rule{
		{Name: "", Limit: 1, Per: time.Second},
		{Name: "x", Limit: 0, Per: time.Second},
		{Name: "x", Limit: 1, Per: 0},
	} {
		if _, err := m.Allow(ctx, rule, "k"); err == nil {
			t.Errorf("Allow with %+v succeeded, want an error", rule)
		}
	}
}

func TestConcurrentUseNeverOverAllows(t *testing.T) {
	m, _ := newTestMemory(100)
	rule := Rule{Name: "c", Limit: 100, Per: time.Hour}

	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if r, _ := m.Allow(ctx, rule, "k"); r.Allowed {
					mu.Lock()
					allowed++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if allowed != 100 {
		t.Errorf("500 concurrent requests: %d allowed, want exactly 100", allowed)
	}
}

func TestParseRule(t *testing.T) {
	tests := []struct {
		in    string
		limit int
		per   time.Duration
	}{
		{"600/1m", 600, time.Minute},
		{"5/15m", 5, 15 * time.Minute},
		{"1000/s", 1000, time.Second},
		{" 10 / 1h ", 10, time.Hour},
	}
	for _, tt := range tests {
		r, err := ParseRule("n", tt.in)
		if err != nil {
			t.Errorf("ParseRule(%q): %v", tt.in, err)
			continue
		}
		if r.Name != "n" || r.Limit != tt.limit || r.Per != tt.per {
			t.Errorf("ParseRule(%q) = %+v, want %d per %v", tt.in, r, tt.limit, tt.per)
		}
	}

	for _, bad := range []string{"", "600", "x/1m", "600/forever", "0/1m", "-5/1m", "5/0s"} {
		if _, err := ParseRule("n", bad); err == nil {
			t.Errorf("ParseRule(%q) succeeded, want an error", bad)
		}
	}
}

func ExampleRule_String() {
	fmt.Println(Rule{Name: "n", Limit: 600, Per: time.Minute})
	// Output: 600/1m0s
}
