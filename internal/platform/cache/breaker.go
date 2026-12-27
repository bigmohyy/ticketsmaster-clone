package cache

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// coolDown is how long the breaker skips every call once open, before a
// single call probes Redis again (decided 2026-12-08: option B, the limits
// Redis's fallback uses the same 5 s).
const coolDown = 5 * time.Second

// The breaker opens after failureThreshold failures within failureWindow
// (decided 2026-12-08, after review): one timeout under load says little,
// three in a second say Redis is in trouble. Tuned with k6 in Phase 2.
const (
	failureThreshold = 3
	failureWindow    = time.Second
)

// minBlameBudget is the least time a call (or a dial) must have had for
// its timeout to count as Redis failing. Redis answers in well under a
// millisecond, so a call given 50 ms that got no answer means Redis is down
// or stuck; a call whose caller left it 2 ms (a request at the end of its
// own deadline, after a slow Postgres query) says nothing about Redis, and
// must not cut the cache off for everyone.
const minBlameBudget = 50 * time.Millisecond

// ErrSkipped is the error (wrapped, after the call's name) of a call the
// breaker skipped because it is open. It means the same as a failed call,
// "the cache is unavailable", and callers handle it the same way: a read is
// a miss, a write or delete didn't happen. Only logging may tell it apart
// (errors.Is), since the breaker already reports the outage, with the
// number of calls it didn't send.
var ErrSkipped = errors.New("cache redis unavailable, call skipped")

// bypassKey marks a context whose calls go to Redis even while the breaker
// is open (BypassBreaker).
type bypassKey struct{}

// BypassBreaker returns a context whose calls always go to Redis, with
// their usual time limit, breaker open or not, and neither open nor close
// it (their dials still count, see dialHook). For the few writes that
// must not be skipped (decided 2026-12-08, after review: option A): the
// session cache's "deleted" markers (logout, log out everywhere, the
// password change) and the delete after a session's slide. Skipping a
// marker would let a cached copy of a deleted session work again once the
// breaker closes, for up to the entry's 5 minutes.
func BypassBreaker(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassKey{}, true)
}

func bypassesBreaker(ctx context.Context) bool {
	b, _ := ctx.Value(bypassKey{}).(bool)
	return b
}

// breaker stops calls to the cache Redis while it is failing, so that
// during an outage they fail at once instead of each waiting its full
// deadline (200 ms; 2 s for SetMany). Without it, the worker's hold expiry,
// which clears the seat cache once per hold, freed only about five holds a
// second while Redis didn't answer.
//
// It works like the limits Redis's breaker (ratelimit/breaker.go): once
// open, every call is skipped for coolDown; then a single call probes
// Redis while the others are still skipped, so the end of each cool-down
// doesn't send every call in flight to a Redis that may still be down. An
// answer closes it, a failure opens it for another coolDown. While closed,
// it opens after failureThreshold failures within failureWindow.
//
// What counts (classify, and dialHook for dials):
//   - A failure: a timeout of a call that had a connection (a network
//     read or write, when the call had at least minBlameBudget), a
//     connection refused, reset or closed by the server, a failed dial
//     (counted once, by dialHook, whoever waited for it), or an error
//     reply saying Redis can't serve (LOADING, MASTERDOWN, READONLY, OOM,
//     max clients).
//   - An answer: success, a miss (redis.Nil), any other error reply.
//   - Neither: waiting for a connection (the pool's timeout, the pool
//     exhausted, or the call's deadline passing before it had a
//     connection; decided 2026-12-08: the pool being busy is load, not
//     Redis failing, and a dial that fails is counted by dialHook), the
//     caller's own context cancelled, a timeout the caller left less than
//     minBlameBudget for, the client closed (shutdown), anything else. A
//     probe that ends this way lets the next call probe.
//
// Pipelined calls (CountDistinct, SetMany) don't help open it when Redis
// is stuck (decided 2026-12-08, case (a)): go-redis reports their timeout
// as the context's own deadline, which classify can't tell from a wait for
// a connection. They still give up after their own limit (200 ms; 2 s for
// SetMany), and the other calls open it. Checked with k6 in Phase 2.
//
// One breaker per client (*Redis), safe for concurrent use. Its log lines:
// one WARN each time it opens, always; while it stays open (failed probes,
// failed dials), at most one every 10 s (logging.Throttled), with the calls
// not sent so far; one INFO when it closes, with the total.
type breaker struct {
	now   func() time.Time // replaced in tests
	lines *logging.Throttled

	mu       sync.Mutex
	open     bool        // Redis failed and hasn't answered since
	recent   []time.Time // while closed: the latest failures, at most failureThreshold
	until    time.Time   // while open: no probe before this
	probing  bool        // while open: one call is trying Redis now
	openedAt time.Time   // when this outage started
	notSent  int64       // calls skipped in this outage

	openings uint64 // since the program started, for metrics
	skipped  uint64 // calls skipped since the program started, for metrics
}

// BreakerStats is the cache breaker's state, for metrics.
type BreakerStats struct {
	Open     bool   // calls skip Redis now
	Openings uint64 // times it opened since the program started
	Skipped  uint64 // calls not sent to Redis since the program started
}

// stats returns the breaker's state.
func (b *breaker) stats() BreakerStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BreakerStats{Open: b.open, Openings: b.openings, Skipped: b.skipped}
}

func newBreaker(now func() time.Time) *breaker {
	return &breaker{now: now, lines: logging.NewThrottled(logging.ThrottleEvery, now)}
}

// allow reports whether this call may use Redis, and whether it is the
// single probe sent while the breaker is open. A call not allowed is
// counted as not sent.
func (b *breaker) allow() (ok, probe bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case !b.open:
		return true, false
	case b.probing || b.now().Before(b.until):
		b.notSent++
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
	failed                  // Redis is down, stuck or can't serve
	neither                 // says nothing about Redis
)

// cannotServe reports whether err is an error reply by which a running
// Redis says it can't serve: loading its data, its master down, read-only
// (a replica, or a failover), out of memory, too many clients. go-redis's
// own matchers, so a reply it reports as a typed error is matched too.
func cannotServe(err error) bool {
	return redis.IsLoadingError(err) || redis.IsMasterDownError(err) || redis.IsReadOnlyError(err) ||
		redis.IsOOMError(err) || redis.IsMaxClientsError(err)
}

// classify says what err, from a call given budget under the caller's
// context ctx, says about Redis (see breaker).
func classify(ctx context.Context, budget time.Duration, err error) outcome {
	var (
		reply redis.Error // includes redis.Nil, a miss
		op    *net.OpError
	)
	switch {
	case err == nil:
		return answered
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, redis.ErrClosed):
		return neither
	case cannotServe(err):
		return failed
	case errors.As(err, &reply):
		return answered
	case errors.Is(err, redis.ErrPoolTimeout), errors.Is(err, redis.ErrPoolExhausted):
		return neither // the pool is busy: load, not an outage
	case errors.As(err, &op) && op.Op == "dial":
		return neither // dialHook counted it when the dial failed
	case errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, os.ErrDeadlineExceeded):
		// The context's own error, not a network timeout: go-redis returns
		// it when the deadline passes before the call had a connection (the
		// pool's wait, or a dial in progress: dialHook counts the dial).
		return neither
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
		b.fail(ctx, err)
	default:
		if probe {
			b.mu.Lock()
			b.probing = false
			b.mu.Unlock()
		}
	}
}

// fail counts a failure: while closed, it opens the breaker at the
// failureThreshold-th within failureWindow; while open, it keeps it open
// for another coolDown.
func (b *breaker) fail(ctx context.Context, err error) {
	b.mu.Lock()
	now := b.now()
	opening := !b.open
	if opening {
		b.recent = append(b.recent, now)
		if len(b.recent) > failureThreshold {
			b.recent = b.recent[1:]
		}
		if len(b.recent) < failureThreshold || now.Sub(b.recent[0]) > failureWindow {
			b.mu.Unlock()
			return
		}
		b.open, b.openedAt, b.notSent, b.recent = true, now, 0, nil
		b.openings++
	}
	b.probing = false
	b.until = now.Add(coolDown)
	notSent, downFor := b.notSent, now.Sub(b.openedAt)
	b.mu.Unlock()

	args := []any{"error", err, "retry_in", coolDown.String(), "calls_not_sent", notSent, "down_for", downFor.Round(time.Millisecond).String()}
	if opening {
		slog.WarnContext(ctx, "cache redis unavailable; skipping its calls, reads go to the database", args...)
		return
	}
	b.lines.Warn(ctx, "cache redis still unavailable; skipping its calls", args...)
}

// close closes the breaker: Redis answered.
func (b *breaker) close(ctx context.Context) {
	b.mu.Lock()
	if !b.open {
		b.mu.Unlock()
		return
	}
	notSent, downFor := b.notSent, b.now().Sub(b.openedAt)
	b.open, b.probing, b.notSent = false, false, 0
	b.mu.Unlock()

	slog.InfoContext(ctx, "cache redis is back", "calls_not_sent", notSent, "down_for", downFor.Round(time.Millisecond).String())
}

// dialHook is a go-redis hook counting each failed dial as one failure,
// whoever waited for it: a call waiting for a dial that times out only
// sees its own deadline (classify can't tell it from a busy pool), and
// several calls may wait for one dial.
//
// In go-redis v9.23, a call's dial runs on a context detached from the
// caller (context.Background, so the dial outlives a caller that leaves),
// with its own deadline: the client's DialTimeout, 200 ms (redisx). So a
// dial is never cancelled by a caller, and always has its full budget. The
// checks for a cancelled context and a short budget are defensive: they
// keep a dial the caller ended from counting, should a later go-redis pass
// the caller's context through.
type dialHook struct{ b *breaker }

// DialHook wraps go-redis's dialer: a dial that fails counts as one
// failure of Redis (see dialHook).
func (h dialHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		budget := time.Duration(1<<63 - 1)
		if deadline, ok := ctx.Deadline(); ok {
			budget = time.Until(deadline)
		}
		conn, err := next(ctx, network, addr)
		if err != nil && budget >= minBlameBudget && !errors.Is(ctx.Err(), context.Canceled) && !errors.Is(err, redis.ErrClosed) {
			h.b.fail(ctx, err)
		}
		return conn, err
	}
}

// ProcessHook leaves commands as they are: Redis.call classifies their
// outcome itself.
func (dialHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }

// ProcessPipelineHook leaves pipelines as they are, like ProcessHook.
func (dialHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// isTimeout reports whether err is a timeout: a deadline, or a network
// read or write that took too long.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isConnectionError reports whether err means the connection to Redis
// failed: refused, reset or closed by the server.
func isConnectionError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
