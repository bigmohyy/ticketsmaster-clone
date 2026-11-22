package ratelimit

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"
)

// fallbackCoolDown is how long Fallback uses the backup after the primary
// fails, before trying the primary again. Without it, every request during
// an outage would first wait for the primary to time out, and log a warning.
const fallbackCoolDown = 5 * time.Second

// Fallback is a Limiter that uses primary (Redis) and, when primary fails,
// backup (Memory) instead: rate limiting must never take the API down, and
// limits should stay on even while Redis is away (decided 2026-11-22).
//
// What counts as a failure of primary, and what doesn't:
//   - The request's own context ending (the client went away, or its
//     deadline passed) is not primary's fault: nothing is switched, and the
//     context's error is returned.
//   - An invalid rule is our bug, not an outage: it is returned as an error.
//   - Any other error is an outage: backup answers, and primary is left
//     alone for fallbackCoolDown. Then a single request probes primary while
//     the others keep using backup, so the end of each cool-down doesn't
//     send every request in flight to a Redis that may still be down.
//   - A timeout is an outage too, but primary may have counted the action
//     just before its answer was lost, so backup only looks (Peek) instead
//     of counting it a second time.
//
// While backup answers, limits are per API instance, as they were before
// Redis; its counts are not copied to Redis afterwards.
//
// The middleware and services see one Limiter and can't tell which answered:
// the decorator pattern again, like catalog.CachedStore.
type Fallback struct {
	primary Limiter
	backup  Limiter
	now     func() time.Time // replaced in tests

	mu        sync.Mutex
	down      bool      // primary failed and hasn't answered since
	downUntil time.Time // while down: don't try primary before this
	probing   bool      // while down: one request is trying primary now
}

// NewFallback returns a limiter using primary, or backup while primary is
// failing.
func NewFallback(primary, backup Limiter) *Fallback {
	return &Fallback{primary: primary, backup: backup, now: time.Now}
}

// MarkUnavailable starts the fallback in its "primary is down" state, for
// when primary is known to be unreachable already (its startup check
// failed), so the first requests don't each wait for it to time out.
func (f *Fallback) MarkUnavailable(ctx context.Context, err error) {
	f.failed(ctx, err)
}

// Allow counts one action, in primary if it is available, else in backup.
func (f *Fallback) Allow(ctx context.Context, rule Rule, key string) (Result, error) {
	return f.check(ctx, rule, key, Limiter.Allow)
}

// Peek reports whether an action would be allowed, without counting it.
func (f *Fallback) Peek(ctx context.Context, rule Rule, key string) (Result, error) {
	return f.check(ctx, rule, key, Limiter.Peek)
}

// Reset forgets key in both limiters, and always tries primary, even during
// a cool-down: backup may hold counts from an outage, and a reset that
// missed primary would leave its old counts there (a fan who just logged in
// would keep their earlier failed attempts). Resets are rare (a successful
// login), so the possible wait doesn't matter. Errors from either are
// returned, so the caller knows the reset didn't fully happen.
func (f *Fallback) Reset(ctx context.Context, rule Rule, key string) error {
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

// check asks primary when it is available, and backup otherwise.
func (f *Fallback) check(ctx context.Context, rule Rule, key string,
	call func(Limiter, context.Context, Rule, string) (Result, error)) (Result, error) {
	if err := rule.validate(); err != nil {
		return Result{}, err // our bug, not an outage
	}

	use, probe := f.tryPrimary()
	if !use {
		return call(f.backup, ctx, rule, key)
	}

	res, err := call(f.primary, ctx, rule, key)
	switch {
	case err == nil:
		f.answered(ctx, probe)
		return res, nil
	case ctx.Err() != nil:
		// The request itself ended: primary isn't at fault, and nobody is
		// waiting for the answer.
		f.endProbe(probe)
		return Result{}, ctx.Err()
	case isTimeout(err):
		// Primary may have counted the action before its answer was lost:
		// answer from backup without counting it there too.
		f.failed(ctx, err)
		return f.backup.Peek(ctx, rule, key)
	default:
		f.failed(ctx, err)
		return call(f.backup, ctx, rule, key)
	}
}

// tryPrimary reports whether to use primary for this call, and whether this
// call is the single probe sent while primary is down.
func (f *Fallback) tryPrimary() (use, probe bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case !f.down:
		return true, false
	case f.now().Before(f.downUntil) || f.probing:
		return false, false
	default:
		f.probing = true
		return true, true
	}
}

// endProbe lets another request probe, when this one ended without an answer.
func (f *Fallback) endProbe(probe bool) {
	if !probe {
		return
	}
	f.mu.Lock()
	f.probing = false
	f.mu.Unlock()
}

// failed switches to backup for the cool-down. Only the first failure of an
// outage is logged as a warning, so an outage doesn't flood the log.
func (f *Fallback) failed(ctx context.Context, err error) {
	f.mu.Lock()
	firstFailure := !f.down
	f.down = true
	f.probing = false
	f.downUntil = f.now().Add(fallbackCoolDown)
	f.mu.Unlock()

	if firstFailure {
		slog.WarnContext(ctx, "rate limit store unavailable, using memory", "error", err,
			"retry_in", fallbackCoolDown.String())
	}
}

// answered records that primary works (again).
func (f *Fallback) answered(ctx context.Context, probe bool) {
	f.mu.Lock()
	wasDown := f.down
	f.down = false
	if probe {
		f.probing = false
	}
	f.mu.Unlock()

	if wasDown {
		slog.InfoContext(ctx, "rate limit store is back")
	}
}

// isTimeout reports whether err is a timeout: the call's own deadline, or a
// network read or write that took too long.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
