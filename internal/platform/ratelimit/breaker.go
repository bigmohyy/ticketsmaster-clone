package ratelimit

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"
)

// fallbackCoolDown is how long a fallback uses its backup after the
// primary fails, before trying the primary again. Without it, every request
// during an outage would first wait for the primary to time out, and log a
// warning.
const fallbackCoolDown = 5 * time.Second

// breaker decides, for a fallback (Fallback, LockoutFallback), whether to
// call the primary store (Redis) or go straight to the backup (memory).
//
// After a failure the primary is left alone for fallbackCoolDown. Then a
// single call probes it while the others keep using the backup, so the end
// of each cool-down doesn't send every request in flight to a Redis that
// may still be down. Only the first failure of an outage is logged as a
// warning, and the recovery once, so an outage doesn't flood the log.
type breaker struct {
	store string           // what the primary is, for the log ("rate limit store")
	now   func() time.Time // replaced in tests

	mu        sync.Mutex
	down      bool      // the primary failed and hasn't answered since
	downUntil time.Time // while down: don't try the primary before this
	probing   bool      // while down: one call is trying the primary now

	outages uint64 // since the program started, for metrics
	skipped uint64 // calls sent straight to the backup since the start, for metrics
}

// BreakerStats is a fallback's state, for metrics.
type BreakerStats struct {
	Down    bool   // calls go to the backup (memory) now
	Outages uint64 // times the primary failed while up, since the program started
	Skipped uint64 // calls sent straight to the backup, without trying the primary
}

// stats returns the breaker's state.
func (b *breaker) stats() BreakerStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BreakerStats{Down: b.down, Outages: b.outages, Skipped: b.skipped}
}

// tryPrimary reports whether to use the primary for this call, and whether
// this call is the single probe sent while the primary is down.
func (b *breaker) tryPrimary() (use, probe bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case !b.down:
		return true, false
	case b.now().Before(b.downUntil) || b.probing:
		b.skipped++
		return false, false
	default:
		b.probing = true
		return true, true
	}
}

// endProbe lets another call probe, when this one ended without an answer
// (its own context ended: not the primary's fault).
func (b *breaker) endProbe(probe bool) {
	if !probe {
		return
	}
	b.mu.Lock()
	b.probing = false
	b.mu.Unlock()
}

// failed switches to the backup for the cool-down.
func (b *breaker) failed(ctx context.Context, err error) {
	b.mu.Lock()
	firstFailure := !b.down
	if firstFailure {
		b.outages++
	}
	b.down = true
	b.probing = false
	b.downUntil = b.now().Add(fallbackCoolDown)
	b.mu.Unlock()

	if firstFailure {
		slog.WarnContext(ctx, b.store+" unavailable, using memory", "error", err,
			"retry_in", fallbackCoolDown.String())
	}
}

// answered records that the primary works (again).
func (b *breaker) answered(ctx context.Context, probe bool) {
	b.mu.Lock()
	wasDown := b.down
	b.down = false
	if probe {
		b.probing = false
	}
	b.mu.Unlock()

	if wasDown {
		slog.InfoContext(ctx, b.store+" is back")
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
