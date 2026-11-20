package jobs

import (
	"context"
	"errors"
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
