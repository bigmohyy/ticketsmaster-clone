package ratelimit

import (
	"context"
	"errors"
	"testing"
	"time"
)

// panicky is a Limiter (and, through lockoutOnly, a Lockout) that fails with err, panics while
// panicking is set, and counts its calls.
type panicky struct {
	err       error
	panicking bool
	calls     int
}

func (p *panicky) do() error {
	p.calls++
	if p.panicking {
		panic("primary panicked")
	}
	return p.err
}

func (p *panicky) Allow(context.Context, Rule, string) (Result, error) { return Result{}, p.do() }
func (p *panicky) Peek(context.Context, Rule, string) (Result, error)  { return Result{}, p.do() }
func (p *panicky) Reset(context.Context, Rule, string) error           { return p.do() }

// lockoutOnly is panicky as a Lockout.
type lockoutOnly struct{ p *panicky }

func (l lockoutOnly) Attempt(context.Context, LockoutRule, string) (Attempt, error) {
	return Attempt{}, l.p.do()
}
func (l lockoutOnly) Peek(context.Context, LockoutRule, string) (Attempt, error) {
	return Attempt{}, l.p.do()
}
func (l lockoutOnly) Refund(context.Context, LockoutRule, string) error { return l.p.do() }
func (l lockoutOnly) Reset(context.Context, LockoutRule, string) error  { return l.p.do() }

// A panic in primary while it is the probe releases the probe slot (in a
// defer): the next call probes primary again, instead of every call using
// the backup for good. For both fallbacks.
func TestProbePanicReleasesTheProbe(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	call := func(f func()) {
		defer func() { _ = recover() }()
		f()
	}

	p := &panicky{err: errors.New("redis: connection refused")}
	backup := NewMemory(100)
	backup.now = clock.now
	f := NewFallback(p, backup)
	f.now = clock.now
	_, _ = f.Allow(ctx, testRule, "k") // fails: the cool-down starts
	clock.t = clock.t.Add(fallbackCoolDown)
	p.panicking = true
	call(func() { _, _ = f.Allow(ctx, testRule, "k") }) // the probe panics
	p.panicking, p.err = false, nil
	before := p.calls
	if _, err := f.Allow(ctx, testRule, "k"); err != nil || p.calls != before+1 {
		t.Errorf("Fallback after a panicking probe: %v, primary called %d times; want it probed again", err, p.calls-before)
	}

	lp := &panicky{err: errors.New("redis: connection refused")}
	lf := NewLockoutFallback(lockoutOnly{lp}, NewMemoryLockout(100))
	lf.now = clock.now
	rule := LockoutRule{Name: "test", Failures: 5, Window: time.Minute}
	_, _ = lf.Attempt(ctx, rule, "k")
	clock.t = clock.t.Add(fallbackCoolDown)
	lp.panicking = true
	call(func() { _, _ = lf.Attempt(ctx, rule, "k") })
	lp.panicking, lp.err = false, nil
	before = lp.calls
	if _, err := lf.Attempt(ctx, rule, "k"); err != nil || lp.calls != before+1 {
		t.Errorf("LockoutFallback after a panicking probe: %v, primary called %d times; want it probed again", err, lp.calls-before)
	}
}
