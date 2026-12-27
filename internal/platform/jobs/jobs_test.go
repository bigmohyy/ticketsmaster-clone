package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// runFor runs RunEvery until d has passed and returns how many runs started.
func runFor(t *testing.T, d, interval time.Duration, fn Func) int64 {
	t.Helper()
	var runs atomic.Int64
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()

	done := make(chan struct{})
	go func() {
		RunEvery(ctx, "test", interval, func(ctx context.Context) error {
			runs.Add(1)
			return fn(ctx)
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(d + 2*time.Second):
		t.Fatal("RunEvery did not return after its context was cancelled")
	}
	return runs.Load()
}

func TestRunEveryRunsAtOnceThenOnSchedule(t *testing.T) {
	runs := runFor(t, 250*time.Millisecond, 100*time.Millisecond, func(context.Context) error { return nil })
	// At 0ms (at once), 100ms and 200ms. Timers can be late on a busy
	// machine, so allow one run fewer or more.
	if runs < 2 || runs > 4 {
		t.Errorf("runs = %d, want about 3", runs)
	}
}

func TestRunEveryKeepsGoingAfterErrorsAndPanics(t *testing.T) {
	var n atomic.Int64
	runs := runFor(t, 450*time.Millisecond, 100*time.Millisecond, func(context.Context) error {
		switch n.Add(1) {
		case 1:
			panic("boom")
		case 2:
			return errors.New("failed")
		}
		return nil
	})
	if runs < 3 {
		t.Errorf("runs = %d, want at least 3 (a panic or an error must not stop the job)", runs)
	}
}

func TestRunEveryGivesEachRunADeadline(t *testing.T) {
	var sawDeadline atomic.Bool
	runFor(t, 50*time.Millisecond, time.Hour, func(ctx context.Context) error {
		_, ok := ctx.Deadline()
		sawDeadline.Store(ok)
		return nil
	})
	if !sawDeadline.Load() {
		t.Error("the run's context has no deadline")
	}
}

func TestRunEveryWaitsForTheCurrentRunOnShutdown(t *testing.T) {
	var finished atomic.Bool
	runFor(t, 20*time.Millisecond, time.Hour, func(ctx context.Context) error {
		time.Sleep(100 * time.Millisecond) // still running when ctx is cancelled
		finished.Store(true)
		return nil
	})
	if !finished.Load() {
		t.Error("RunEvery returned before the current run finished")
	}
}

// A run slower than the interval leaves a tick waiting. If the shutdown
// arrives during such a run, no second run may start: it would only fail
// with "context canceled". Without the check, select picks the waiting
// tick half the time, so ten tries almost surely catch it.
func TestRunEveryStartsNoRunAfterShutdown(t *testing.T) {
	for try := range 10 {
		var runs atomic.Int64
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			RunEvery(ctx, "test", 10*time.Millisecond, func(context.Context) error {
				// Run 2, not run 1: the ticker only exists after the first run.
				if runs.Add(1) == 2 {
					cancel()                          // shutdown starts during this run
					time.Sleep(30 * time.Millisecond) // long enough for a tick to wait
				}
				return nil
			})
			close(done)
		}()
		<-done
		if n := runs.Load(); n != 2 {
			t.Fatalf("try %d: %d runs, want 2 (none after the shutdown)", try+1, n)
		}
	}
}

// scheduled runs RunScheduled with s until fn cancels it (or 2 s pass)
// and returns the times its runs started.
func scheduled(t *testing.T, s Schedule, fn func(ctx context.Context, run int, cancel func()) (time.Duration, error)) []time.Time {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var starts []time.Time // only RunScheduled's goroutine appends, read after done
	done := make(chan struct{})
	go func() {
		RunScheduled(ctx, "test", s, func(ctx context.Context) (time.Duration, error) {
			starts = append(starts, time.Now())
			return fn(ctx, len(starts), cancel)
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunScheduled did not return after its context was cancelled")
	}
	return starts
}

// gaps returns the time between consecutive starts.
func gaps(starts []time.Time) []time.Duration {
	var g []time.Duration
	for i := 1; i < len(starts); i++ {
		g = append(g, starts[i].Sub(starts[i-1]))
	}
	return g
}

// The wait a run returns is kept within MinWait and MaxWait: a run asking
// for none (or a negative one: an expiry already due) waits MinWait, one
// asking for longer than MaxWait waits MaxWait, one in between its own.
// The first run starts at once.
func TestRunScheduledKeepsTheWaitWithinItsBounds(t *testing.T) {
	s := Schedule{MinWait: 40 * time.Millisecond, MaxWait: 200 * time.Millisecond, Timeout: time.Second}
	asked := []time.Duration{-time.Second, 0, time.Hour, 100 * time.Millisecond}
	want := []time.Duration{s.MinWait, s.MinWait, s.MaxWait, 100 * time.Millisecond}
	start := time.Now()
	starts := scheduled(t, s, func(_ context.Context, run int, cancel func()) (time.Duration, error) {
		if run > len(asked) {
			cancel()
			return 0, nil
		}
		return asked[run-1], nil
	})
	// One run per asked wait, plus the one that stops it: fewer would let
	// the loop below check nothing.
	if len(starts) != len(asked)+1 {
		t.Fatalf("%d runs; want %d", len(starts), len(asked)+1)
	}
	if first := starts[0].Sub(start); first > 30*time.Millisecond {
		t.Errorf("first run after %s; want at once", first)
	}
	for i, g := range gaps(starts) {
		// Timers are never early, and may be late on a busy machine.
		if g < want[i] || g > want[i]+80*time.Millisecond {
			t.Errorf("wait %d: %s; want about %s (asked %s)", i+1, g, want[i], asked[i])
		}
	}
}

// A schedule that would let a job spin or never run is a bug: it panics
// before the first run.
func TestRunScheduledRejectsAnInvalidSchedule(t *testing.T) {
	// A deadline of its own: a schedule check that let RunScheduled start
	// would loop until the test binary's timeout.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for name, s := range map[string]Schedule{
			"no min wait":            {MinWait: 0, MaxWait: time.Second, Timeout: time.Second},
			"negative min wait":      {MinWait: -time.Second, MaxWait: time.Second, Timeout: time.Second},
			"max wait below the min": {MinWait: 2 * time.Second, MaxWait: time.Second, Timeout: time.Second},
			"no timeout":             {MinWait: time.Second, MaxWait: time.Second, Timeout: 0},
		} {
			func() {
				var ran atomic.Bool
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				defer func() {
					if recover() == nil {
						t.Errorf("%s: no panic", name)
					}
					if ran.Load() {
						t.Errorf("%s: a run started", name)
					}
				}()
				RunScheduled(ctx, "bad", s, func(context.Context) (time.Duration, error) { ran.Store(true); cancel(); return 0, nil })
			}()
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		RunScheduled(ctx, "edge", Schedule{MinWait: time.Second, MaxWait: time.Second, Timeout: time.Second},
			func(context.Context) (time.Duration, error) { return 0, nil }) // MaxWait == MinWait is valid
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunScheduled didn't return within 5 s")
	}
}

// A failed run's wait still applies (the job chose it), and a panic is
// recovered and followed by MaxWait; the job keeps going after both. Each
// run has a deadline.
func TestRunScheduledAfterErrorsAndPanics(t *testing.T) {
	s := Schedule{MinWait: 10 * time.Millisecond, MaxWait: 150 * time.Millisecond, Timeout: time.Second}
	var sawDeadline atomic.Bool
	starts := scheduled(t, s, func(ctx context.Context, run int, cancel func()) (time.Duration, error) {
		_, ok := ctx.Deadline()
		sawDeadline.Store(ok)
		switch run {
		case 1:
			return 50 * time.Millisecond, errors.New("failed")
		case 2:
			panic("boom")
		}
		cancel()
		return 0, nil
	})
	g := gaps(starts)
	if len(g) != 2 || g[0] < 50*time.Millisecond || g[0] > 120*time.Millisecond || g[1] < s.MaxWait {
		t.Errorf("waits %v; want about 50ms after the error, MaxWait (%s) after the panic", g, s.MaxWait)
	}
	if !sawDeadline.Load() {
		t.Error("the run's context has no deadline")
	}
}

// On shutdown the run in progress sees its context cancelled and is waited
// for, and no run starts after it, however short the wait.
func TestRunScheduledStopsOnShutdown(t *testing.T) {
	s := Schedule{MinWait: time.Millisecond, MaxWait: time.Millisecond, Timeout: time.Second}
	var finished atomic.Bool
	starts := scheduled(t, s, func(ctx context.Context, run int, cancel func()) (time.Duration, error) {
		if run == 2 {
			cancel()
			<-ctx.Done() // the run's context ends with the shutdown
			time.Sleep(20 * time.Millisecond)
			finished.Store(true)
		}
		return 0, nil
	})
	if len(starts) != 2 || !finished.Load() {
		t.Errorf("%d runs, the last finished %v; want 2, waited for", len(starts), finished.Load())
	}
}

// errPgxWriteTimeout is the error pgx returns when a cancellation lands
// while a query is being written (seen in CI, 2026-12-27): the flush's
// network error, not context.Canceled.
var errPgxWriteTimeout = fmt.Errorf("list events opening soon: %w", fmt.Errorf("write failed: %w",
	&net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}))

// A run the shutdown stopped is logged at Info, whether it returned
// context.Canceled or the timeout pgx reports for a query cancelled
// mid-write. A real error during the shutdown, and a timeout without one,
// stay at ERROR.
func TestRunOnceShutdownErrors(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		name   string
		parent context.Context
		err    error
		want   string
	}{
		{"shutdown, cancelled", cancelled, fmt.Errorf("query: %w", context.Canceled), "level=INFO msg=\"job run stopped by shutdown\""},
		{"shutdown, pgx's write timeout", cancelled, errPgxWriteTimeout, "level=INFO msg=\"job run stopped by shutdown\""},
		{"shutdown, a database error", cancelled, errors.New("ERROR: relation \"events\" does not exist (SQLSTATE 42P01)"), "level=ERROR msg=\"job run failed\""},
		{"no shutdown, a timeout", context.Background(), errPgxWriteTimeout, "level=ERROR msg=\"job run failed\""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			runOnce(c.parent, logger, time.Second, func(context.Context) error { return c.err })
			if !strings.Contains(logs.String(), c.want) {
				t.Errorf("logged %q, want %s", logs.String(), c.want)
			}
		})
	}
}

func TestCancellationError(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{context.Canceled, true},
		{fmt.Errorf("run: %w", context.Canceled), true},
		{errPgxWriteTimeout, true},
		{os.ErrDeadlineExceeded, true},
		{context.DeadlineExceeded, true}, // a net.Error whose Timeout() is true
		{errors.New("connection refused"), false},
	} {
		if got := CancellationError(c.err); got != c.want {
			t.Errorf("CancellationError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
