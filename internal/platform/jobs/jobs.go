// Package jobs runs background work on a schedule, in the worker process.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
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
	if err != nil && parent.Err() != nil && errors.Is(err, context.Canceled) {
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

// safeCall calls fn and turns a panic into an error, with the stack trace.
func safeCall(ctx context.Context, fn Func) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return fn(ctx)
}
