package cache

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// coolDown is how long the breaker skips every call after Redis failed,
// before a single call probes it again (decided 2026-12-08: option B, the
// limits Redis's fallback uses the same 5 s).
const coolDown = 5 * time.Second

// minBlameBudget is the least time a call must have had for its deadline
// passing to count as Redis failing. Redis answers in well under a
// millisecond, so a call given 50 ms that got no answer means Redis is down
// or stuck; a call whose caller left it 2 ms (a request at the end of its
// own deadline, after a slow Postgres query) says nothing about Redis, and
// must not cut the cache off for everyone for coolDown.
const minBlameBudget = 50 * time.Millisecond

// ErrSkipped is the error (wrapped, after the call's name) of a call the
// breaker skipped because Redis failed less than coolDown ago. It means the
// same as a failed call, "the cache is unavailable", and callers handle it
// the same way: a read is a miss, a write or delete didn't happen. Only
// logging may tell it apart (errors.Is), since the breaker already reports
// the outage, with the number of calls it skipped.
var ErrSkipped = errors.New("cache redis unavailable, call skipped")

// breaker stops calls to the cache Redis while it is failing, so that
// during an outage they fail at once instead of each waiting its full
// deadline (200 ms; 2 s for SetMany). Without it, the worker's hold expiry,
// which clears the seat cache once per hold, freed only about five holds a
// second while Redis didn't answer.
//
// It works like the limits Redis's breaker (ratelimit/breaker.go): after a
// failure, every call is skipped for coolDown; then a single call probes
// Redis while the others are still skipped, so the end of each cool-down
// doesn't send every call in flight to a Redis that may still be down. An
// answer closes it, a failure opens it for another coolDown.
//
// What counts (classify):
//   - A failure: a timeout (the call's deadline, or a network read or
//     write, when the call had at least minBlameBudget) or a connection
//     error (refused, reset, closed by the server, no free connection in
//     time).
//   - An answer: success, a miss (redis.Nil), or an error reply from Redis
//     (it is up, it answered).
//   - Neither: the caller's own context cancelled (the fan left), the
//     caller's deadline when it left the call less than minBlameBudget, the
//     client closed (shutdown), anything else. A probe that ends this way
//     lets the next call probe.
//
// One breaker per client (*Redis), safe for concurrent use. Its log lines:
// one when it opens and while it stays open, at most every 10 s
// (logging.Throttled), with the calls skipped so far; one when it closes,
// with the total.
type breaker struct {
	now   func() time.Time // replaced in tests
	lines *logging.Throttled

	mu       sync.Mutex
	open     bool      // Redis failed and hasn't answered since
	until    time.Time // while open: no probe before this
	probing  bool      // while open: one call is trying Redis now
	openedAt time.Time // when this outage started
	skipped  int64     // calls skipped in this outage
}

func newBreaker(now func() time.Time) *breaker {
	return &breaker{now: now, lines: logging.NewThrottled(logging.ThrottleEvery, now)}
}

// allow reports whether this call may use Redis, and whether it is the
// single probe sent while the breaker is open. A call not allowed is
// counted as skipped.
func (b *breaker) allow() (ok, probe bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case !b.open:
		return true, false
	case b.probing || b.now().Before(b.until):
		b.skipped++
		return false, false
	default:
		b.probing = true
		return true, true
	}
}

// outcome is what a call's error says about Redis.
type outcome int

const (
	answered outcome = iota // Redis is up
	failed                  // Redis is down or stuck
	neither                 // says nothing about Redis
)

// classify says what err, from a call given budget under the caller's
// context ctx, says about Redis (see breaker).
func classify(ctx context.Context, budget time.Duration, err error) outcome {
	var reply redis.Error // includes redis.Nil, a miss
	switch {
	case err == nil:
		return answered
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, redis.ErrClosed):
		return neither
	case errors.As(err, &reply):
		return answered
	case isTimeout(err):
		if budget < minBlameBudget {
			return neither
		}
		return failed
	case isConnectionError(err):
		return failed
	default:
		return neither
	}
}

// record updates the breaker with a call's outcome. probe says whether the
// call was the probe (allow).
func (b *breaker) record(ctx context.Context, probe bool, o outcome, err error) {
	switch o {
	case answered:
		b.close(ctx)
	case failed:
		b.trip(ctx, err)
	default:
		if probe {
			b.mu.Lock()
			b.probing = false
			b.mu.Unlock()
		}
	}
}

// trip opens the breaker, or keeps it open, for another coolDown.
func (b *breaker) trip(ctx context.Context, err error) {
	b.mu.Lock()
	now := b.now()
	if !b.open {
		b.open, b.openedAt, b.skipped = true, now, 0
	}
	b.probing = false
	b.until = now.Add(coolDown)
	skipped, downFor := b.skipped, now.Sub(b.openedAt)
	b.mu.Unlock()

	b.lines.Warn(ctx, "cache redis unavailable; skipping its calls, reads go to the database",
		"error", err, "retry_in", coolDown.String(), "calls_skipped", skipped, "down_for", downFor.Round(time.Millisecond).String())
}

// close closes the breaker: Redis answered.
func (b *breaker) close(ctx context.Context) {
	b.mu.Lock()
	if !b.open {
		b.mu.Unlock()
		return
	}
	skipped, downFor := b.skipped, b.now().Sub(b.openedAt)
	b.open, b.probing, b.skipped = false, false, 0
	b.mu.Unlock()

	slog.InfoContext(ctx, "cache redis is back", "calls_skipped", skipped, "down_for", downFor.Round(time.Millisecond).String())
}

// isTimeout reports whether err is a timeout: the call's deadline, or a
// network read or write that took too long.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isConnectionError reports whether err means no connection to Redis: a
// dial refused or failed, a connection reset or closed by the server, or no
// free connection within the pool's wait.
func isConnectionError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, redis.ErrPoolTimeout)
}
