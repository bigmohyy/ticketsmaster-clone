// Package jobs runs background work on a schedule, in the worker process.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Func is the work of one run. It should stop when ctx is done.
//
// It must be safe to stop at any point, because shutdown cancels ctx in the
// middle of a run: keep each unit of work in one transaction, so a
// cancelled one rolls back and the next run (after a restart) does it again.
type Func func(ctx context.Context) error

// RunEvery runs fn once right away, then every interval, until ctx is
// cancelled.
//
// On shutdown (ctx cancelled), the run in progress sees its context
// cancelled too and should stop quickly; RunEvery returns once it has. It
// does not let the run finish first (decided 2026-11-20): Docker and
// Kubernetes kill a process about 10s after asking it to stop, so a run
// that "must finish" could be cut off anyway, only later. Stopping at once
// and relying on transactions is simpler and just as safe.
//
//   - Runs never overlap: a slow run delays the next one instead of
//     starting a second copy (the ticker drops ticks it can't deliver).
//   - Each run gets a deadline of one interval, so a stuck run (a hung query)
//     can't block every run after it.
//   - A panic in fn is recovered and logged, so one bad run doesn't crash
//     the worker and stop every other job.
func RunEvery(ctx context.Context, name string, interval time.Duration, fn Func) {
	logger := slog.With("job", name)
	logger.Info("job started", "interval", interval.String())

	runOnce(ctx, logger, interval, fn)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			logger.Info("job stopped")
			return
		case <-ticker.C:
			// When a tick and the shutdown arrive together, select picks
			// either one at random; never start a run that is already
			// cancelled.
			if ctx.Err() != nil {
				logger.Info("job stopped")
				return
			}
			runOnce(ctx, logger, interval, fn)
		}
	}
}

// runOnce runs fn with a deadline and logs the outcome.
func runOnce(parent context.Context, logger *slog.Logger, timeout time.Duration, fn Func) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	start := time.Now()
	err := safeCall(ctx, fn)
	duration := time.Since(start)

	// Stopped by the shutdown: expected, so not an error.
	if parent.Err() != nil && CancellationError(err) {
		logger.InfoContext(ctx, "job run stopped by shutdown", "duration_ms", duration.Milliseconds())
		return
	}
	if err != nil {
		logger.ErrorContext(ctx, "job run failed", "error", err, "duration_ms", duration.Milliseconds())
		return
	}
	// Successful runs every minute would flood the log at INFO.
	logger.DebugContext(ctx, "job run finished", "duration_ms", duration.Milliseconds())
}

// CancellationError reports whether err is how a call reports that its
// context was cancelled: context.Canceled, or a timeout. pgx turns most
// cancellations into context.Canceled, but not one that lands while a
// query is being written: that comes back as the network's own "i/o
// timeout" (pgconn's execExtendedSuffix returns the flush error as it is),
// and pgx can also report a pgconn.Timeout. Seen in CI on 2026-12-27: the
// harness's shutdown cancelled warm-cache's query mid-write, and the run
// was logged at ERROR.
//
// Only meaningful once the caller knows its context was cancelled (the
// shutdown): a timeout on its own is a real failure. Any other error, a
// database error during the shutdown included, isn't a cancellation.
func CancellationError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || pgconn.Timeout(err) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// safeCall calls fn and turns a panic into an error, with the stack trace.
func safeCall(ctx context.Context, fn Func) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return fn(ctx)
}

// NextFunc is one run of a job that decides when it runs next: it returns
// how long to wait before the next run, an error or not.
type NextFunc func(ctx context.Context) (wait time.Duration, err error)

// Schedule bounds a RunScheduled job.
type Schedule struct {
	// MinWait and MaxWait bound the wait a run returns; MaxWait is also
	// the wait after a run that panicked.
	MinWait, MaxWait time.Duration
	// Timeout is each run's deadline.
	Timeout time.Duration
}

// RunScheduled runs fn once right away, then again after the wait each run
// returns, kept within [MinWait, MaxWait], until ctx is cancelled (the
// hold-expiry job: it wakes at the next expiry; Step 4 design 4.8). It has
// RunEvery's guarantees: runs never overlap (the wait starts when a run
// ends), each run has a deadline (Timeout), a panic is recovered and
// logged (then MaxWait), and on shutdown the run in progress is cancelled,
// not finished, and waited for. A failed run is logged at ERROR, like
// RunEvery's, and the wait it returned still applies.
//
// It panics when s is invalid (MinWait or Timeout not positive, MaxWait
// below MinWait): a schedule is fixed in code, so that is a bug, and a
// MinWait of 0 would let a job that keeps failing spin.
func RunScheduled(ctx context.Context, name string, s Schedule, fn NextFunc) {
	if s.MinWait <= 0 || s.MaxWait < s.MinWait || s.Timeout <= 0 {
		panic(fmt.Sprintf("jobs: invalid schedule for %s: min wait %s, max wait %s, timeout %s", name, s.MinWait, s.MaxWait, s.Timeout))
	}
	logger := slog.With("job", name)
	logger.Info("job started", "min_wait", s.MinWait.String(), "max_wait", s.MaxWait.String())
	for {
		wait := s.MaxWait // kept when the run panics
		runOnce(ctx, logger, s.Timeout, func(ctx context.Context) error {
			w, err := fn(ctx)
			wait = w
			return err
		})
		wait = min(max(wait, s.MinWait), s.MaxWait)

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			logger.Info("job stopped")
			return
		case <-timer.C:
			// As in RunEvery: never start a run that is already cancelled.
			if ctx.Err() != nil {
				logger.Info("job stopped")
				return
			}
		}
	}
}
