package ratelimit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// errRefused is what a stopped Redis answers.
var errRefused = errors.New("redis: connection refused")

// brokenLimiter answers like inner while err is nil, and fails with err
// otherwise (like a Redis that is down). It counts its calls. With
// countBeforeFailing, it counts the action in inner and then fails, like a
// Redis whose answer was lost after the script ran.
type brokenLimiter struct {
	mu                 sync.Mutex
	err                error
	countBeforeFailing bool
	calls              int
	inner              *Memory
}

func (b *brokenLimiter) setErr(err error) {
	b.mu.Lock()
	b.err = err
	b.mu.Unlock()
}

func (b *brokenLimiter) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func (b *brokenLimiter) do(ctx context.Context, f func() (Result, error)) (Result, error) {
	b.mu.Lock()
	b.calls++
	err, countFirst := b.err, b.countBeforeFailing
	b.mu.Unlock()
	if err == nil {
		return f()
	}
	if countFirst {
		_, _ = f()
	}
	return Result{}, err
}

func (b *brokenLimiter) Allow(ctx context.Context, rule Rule, key string) (Result, error) {
	return b.do(ctx, func() (Result, error) { return b.inner.Allow(ctx, rule, key) })
}

func (b *brokenLimiter) Peek(ctx context.Context, rule Rule, key string) (Result, error) {
	return b.do(ctx, func() (Result, error) { return b.inner.Peek(ctx, rule, key) })
}

func (b *brokenLimiter) Reset(ctx context.Context, rule Rule, key string) error {
	_, err := b.do(ctx, func() (Result, error) { return Result{}, b.inner.Reset(ctx, rule, key) })
	return err
}

// newTestFallback returns a Fallback on a fake clock, with a primary that
// can be broken and a memory backup.
func newTestFallback() (*Fallback, *brokenLimiter, *Memory, *fakeClock) {
	clock := &fakeClock{t: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)}
	primary := &brokenLimiter{inner: NewMemory(100)}
	backup := NewMemory(100)
	backup.now = clock.now
	f := NewFallback(primary, backup)
	f.now = clock.now
	return f, primary, backup, clock
}

var testRule = Rule{Name: "test", Limit: 2, Per: time.Minute}

func TestFallbackUsesPrimaryWhileItWorks(t *testing.T) {
	f, primary, backup, _ := newTestFallback()

	if res, err := f.Allow(ctx, testRule, "k"); err != nil || !res.Allowed {
		t.Fatalf("Allow = %+v, %v", res, err)
	}
	if primary.callCount() != 1 {
		t.Errorf("primary called %d times, want 1", primary.callCount())
	}
	if res, _ := backup.Peek(ctx, testRule, "k"); res.Remaining != 2 {
		t.Error("the backup counted an action while the primary worked")
	}
}

// Limits stay on during an outage: the backup counts and refuses.
func TestFallbackKeepsLimitingWhenPrimaryFails(t *testing.T) {
	f, primary, _, _ := newTestFallback()
	primary.setErr(errRefused)

	for i, wantAllowed := range []bool{true, true, false} {
		res, err := f.Allow(ctx, testRule, "k")
		if err != nil {
			t.Fatalf("Allow %d: %v; a broken primary must never become an error", i+1, err)
		}
		if res.Allowed != wantAllowed {
			t.Errorf("Allow %d: allowed = %v, want %v (the backup's limit)", i+1, res.Allowed, wantAllowed)
		}
	}
}

// After a failure the primary is left alone for the cool-down, so requests
// during an outage don't each wait for it to time out.
func TestFallbackWaitsBeforeTryingPrimaryAgain(t *testing.T) {
	f, primary, _, clock := newTestFallback()
	primary.setErr(errRefused)

	_, _ = f.Allow(ctx, testRule, "a")
	_, _ = f.Allow(ctx, testRule, "b")
	_, _ = f.Allow(ctx, testRule, "c")
	if primary.callCount() != 1 {
		t.Errorf("primary called %d times during the cool-down, want 1 (the failure)", primary.callCount())
	}

	// The cool-down passes and the primary has recovered.
	primary.setErr(nil)
	clock.advance(fallbackCoolDown)
	_, _ = f.Allow(ctx, testRule, "d")
	if primary.callCount() != 2 {
		t.Errorf("primary called %d times after the cool-down, want 2", primary.callCount())
	}
}

// A request that ends by itself (the client went away, or its deadline
// passed) is not a Redis outage: nothing switches to memory, nothing is
// logged as a warning.
func TestFallbackIgnoresTheRequestsOwnCancellation(t *testing.T) {
	f, primary, _, _ := newTestFallback()
	logs := captureLogs(t)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	primary.setErr(fmt.Errorf("rate limit: %w", context.Canceled)) // what go-redis returns then

	if _, err := f.Allow(cancelled, testRule, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}

	// The next, normal request still goes to the primary.
	primary.setErr(nil)
	_, _ = f.Allow(ctx, testRule, "k")
	if primary.callCount() != 2 {
		t.Errorf("primary called %d times, want 2: a cancelled request must not switch to memory", primary.callCount())
	}
	if strings.Contains(logs.String(), "unavailable") {
		t.Errorf("a cancelled request was logged as an outage: %s", logs.String())
	}
}

// An invalid rule is our bug: it is an error, not an outage.
func TestFallbackRejectsAnInvalidRuleWithoutSwitching(t *testing.T) {
	f, primary, _, _ := newTestFallback()

	if _, err := f.Allow(ctx, Rule{Name: "bad"}, "k"); err == nil {
		t.Fatal("want an error for an invalid rule")
	}
	if primary.callCount() != 0 {
		t.Error("the primary was called with an invalid rule")
	}
	_, _ = f.Allow(ctx, testRule, "k")
	if primary.callCount() != 1 {
		t.Error("an invalid rule switched the fallback to memory")
	}
}

// When the primary times out, it may already have counted the action. The
// backup then answers without counting it a second time.
func TestFallbackDoesNotCountTwiceAfterATimeout(t *testing.T) {
	f, primary, backup, _ := newTestFallback()
	primary.setErr(fmt.Errorf("rate limit: %w", context.DeadlineExceeded))
	primary.countBeforeFailing = true

	res, err := f.Allow(ctx, testRule, "k")
	if err != nil || !res.Allowed {
		t.Fatalf("Allow = %+v, %v; want allowed", res, err)
	}
	if left, _ := backup.Peek(ctx, testRule, "k"); left.Remaining != 2 {
		t.Errorf("the backup counted the action too: %d left, want 2", left.Remaining)
	}
}

// netTimeout is what go-redis returns when a read or write times out.
type netTimeout struct{}

func (netTimeout) Error() string   { return "read tcp: i/o timeout" }
func (netTimeout) Timeout() bool   { return true }
func (netTimeout) Temporary() bool { return true }

// A timeout is an outage like any other: the requests after it use the
// backup for the cool-down, instead of each waiting 200ms for the primary.
// Both kinds of timeout count: the call's deadline and a network timeout.
func TestFallbackSwitchesToBackupAfterATimeout(t *testing.T) {
	for name, timeout := range map[string]error{
		"deadline":        fmt.Errorf("rate limit: %w", context.DeadlineExceeded),
		"network timeout": fmt.Errorf("rate limit: %w", netTimeout{}),
	} {
		t.Run(name, func(t *testing.T) {
			f, primary, backup, _ := newTestFallback()
			primary.setErr(timeout)

			_, _ = f.Allow(ctx, testRule, "k") // times out: Peek only
			if _, err := f.Allow(ctx, testRule, "k"); err != nil {
				t.Fatalf("Allow after the timeout: %v", err)
			}
			if primary.callCount() != 1 {
				t.Errorf("primary called %d times, want 1: the call after a timeout must use the backup", primary.callCount())
			}
			if res, _ := backup.Peek(ctx, testRule, "k"); res.Remaining != 1 {
				t.Errorf("backup has %d left, want 1: the second call is counted there", res.Remaining)
			}
		})
	}
}

// At the end of a cool-down, one request probes the primary; the others
// keep using the backup until it has answered.
func TestFallbackSendsOneProbeAfterTheCoolDown(t *testing.T) {
	f, primary, _, clock := newTestFallback()
	primary.setErr(errRefused)
	_, _ = f.Allow(ctx, testRule, "a") // the outage starts

	clock.advance(fallbackCoolDown)
	use, probe := f.tryPrimary()
	if !use || !probe {
		t.Fatalf("first call after the cool-down: use = %v, probe = %v; want the probe", use, probe)
	}
	if use, _ := f.tryPrimary(); use {
		t.Error("a second request went to the primary while the probe was still out")
	}
	f.answered(ctx, true) // the probe succeeds
	if use, probe := f.tryPrimary(); !use || probe {
		t.Errorf("after a good probe: use = %v, probe = %v; want everyone back on the primary", use, probe)
	}
}

// A failed startup check starts in the "down" state, so the first requests
// don't each wait for an unreachable primary.
func TestFallbackCanStartUnavailable(t *testing.T) {
	f, primary, _, _ := newTestFallback()
	f.MarkUnavailable(ctx, errRefused)

	_, _ = f.Allow(ctx, testRule, "k")
	if primary.callCount() != 0 {
		t.Errorf("primary called %d times right after MarkUnavailable, want 0", primary.callCount())
	}
}

// Reset clears the key everywhere: the backup may hold counts from an
// outage, and a successful login must clear those too.
func TestFallbackResetClearsBothLimiters(t *testing.T) {
	f, primary, backup, clock := newTestFallback()

	primary.setErr(errRefused)
	_, _ = f.Allow(ctx, testRule, "k") // counted in the backup
	_, _ = f.Allow(ctx, testRule, "k")
	primary.setErr(nil)
	clock.advance(fallbackCoolDown)
	_, _ = primary.inner.Allow(ctx, testRule, "k") // and in the primary

	if err := f.Reset(ctx, testRule, "k"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	for name, l := range map[string]Limiter{"primary": primary.inner, "backup": backup} {
		if res, _ := l.Peek(ctx, testRule, "k"); res.Remaining != 2 {
			t.Errorf("%s still has %d left after Reset, want a full bucket (2)", name, res.Remaining)
		}
	}
}

// A Reset during a cool-down still reaches the primary (the outage may be
// over), and if the primary can't reset, the caller hears about it.
func TestFallbackResetTriesPrimaryEvenDuringTheCoolDown(t *testing.T) {
	f, primary, _, _ := newTestFallback()
	_, _ = primary.inner.Allow(ctx, testRule, "k") // an old count in the primary
	primary.setErr(errRefused)
	_, _ = f.Allow(ctx, testRule, "other") // the outage starts: cool-down

	if err := f.Reset(ctx, testRule, "k"); !errors.Is(err, errRefused) {
		t.Errorf("Reset err = %v, want the primary's error", err)
	}

	primary.setErr(nil) // Redis is back, still inside the cool-down
	if err := f.Reset(ctx, testRule, "k"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if res, _ := primary.inner.Peek(ctx, testRule, "k"); res.Remaining != 2 {
		t.Errorf("the primary still has %d left, want the reset to have reached it", res.Remaining)
	}
}

// Many requests at once, during an outage and its recovery: run with -race.
func TestFallbackUnderConcurrency(t *testing.T) {
	f, primary, _, clock := newTestFallback()
	rule := Rule{Name: "test", Limit: 1000, Per: time.Minute}

	var wg sync.WaitGroup
	for i := range 200 {
		if i == 50 {
			primary.setErr(errRefused) // the outage starts mid-way
		}
		if i == 150 {
			primary.setErr(nil) // and ends
			clock.advance(fallbackCoolDown)
		}
		wg.Go(func() {
			if _, err := f.Allow(ctx, rule, fmt.Sprint(i%7)); err != nil {
				t.Errorf("Allow: %v", err)
			}
		})
	}
	wg.Wait()
}

// logBuffer is a buffer that logs can be written to and read from at the
// same time: slog's handler locks only its own writes, not our reads.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs sends slog's default logger to a buffer for this test. Tests
// using it change a global, so they must not run in parallel.
func captureLogs(t *testing.T) *logBuffer {
	t.Helper()
	buf := &logBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// Stats, for metrics: an outage counts once however many calls fail, the
// calls sent straight to memory count as skipped, and the state follows
// the primary.
func TestFallbackStats(t *testing.T) {
	f, primary, _, clock := newTestFallback()
	if got := f.Stats(); got != (BreakerStats{}) {
		t.Fatalf("Stats at the start = %+v, want zero", got)
	}

	primary.setErr(errRefused)
	_, _ = f.Allow(ctx, testRule, "a") // fails: down
	_, _ = f.Allow(ctx, testRule, "b") // skipped
	_, _ = f.Allow(ctx, testRule, "c") // skipped
	if got, want := f.Stats(), (BreakerStats{Down: true, Outages: 1, Skipped: 2}); got != want {
		t.Errorf("Stats during the outage = %+v, want %+v", got, want)
	}

	clock.advance(fallbackCoolDown)
	_, _ = f.Allow(ctx, testRule, "d") // the probe fails: the same outage
	primary.setErr(nil)
	clock.advance(fallbackCoolDown)
	_, _ = f.Allow(ctx, testRule, "e") // the probe answers
	if got, want := f.Stats(), (BreakerStats{Outages: 1, Skipped: 2}); got != want {
		t.Errorf("Stats after the recovery = %+v, want %+v", got, want)
	}

	primary.setErr(errRefused)
	_, _ = f.Allow(ctx, testRule, "f")
	if got := f.Stats(); !got.Down || got.Outages != 2 {
		t.Errorf("Stats after a second outage = %+v, want down with 2 outages", got)
	}
}
