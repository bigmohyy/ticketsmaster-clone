package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
)

// fakeDeleter is an expiredSessionDeleter that returns a fixed result.
type fakeDeleter struct {
	result auth.CleanupResult
	err    error
}

func (f fakeDeleter) DeleteExpired(context.Context) (auth.CleanupResult, error) {
	return f.result, f.err
}

// captureLogs sends the default logger to a buffer for one test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

// One Info line per run that deleted something, naming its job, with
// finished telling a complete run from a cut-off one; nothing on a run
// with nothing deleted (decided 2026-11-30, option 4A). Errors are always
// returned, for RunEvery to log at ERROR.
func TestCleanSessionsLogging(t *testing.T) {
	failure := errors.New("session cleanup (failed after deleting 3): boom")
	for name, tt := range map[string]struct {
		fake fakeDeleter
		want string // "" for no line
	}{
		"nothing deleted":           {fakeDeleter{auth.CleanupResult{Batches: 1}, nil}, ""},
		"some deleted":              {fakeDeleter{auth.CleanupResult{Deleted: 5, Batches: 2}, nil}, "finished=true"},
		"some deleted, then failed": {fakeDeleter{auth.CleanupResult{Deleted: 3, Batches: 1}, failure}, "finished=false"},
		"failed at once":            {fakeDeleter{auth.CleanupResult{}, failure}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			err := cleanSessions(context.Background(), tt.fake)
			if !errors.Is(err, tt.fake.err) {
				t.Errorf("err = %v, want %v returned", err, tt.fake.err)
			}
			text := logs.String()
			if tt.want == "" {
				if text != "" {
					t.Errorf("logged %q, want nothing", text)
				}
				return
			}
			for _, part := range []string{"level=INFO", `msg="expired sessions deleted"`, "job=session-cleanup",
				"deleted=" + strconv.FormatInt(tt.fake.result.Deleted, 10), tt.want} {
				if !strings.Contains(text, part) {
					t.Errorf("logged %q, want %q in it", text, part)
				}
			}
		})
	}
}

// fakeExpirer is a holdExpirer with fixed answers.
type fakeExpirer struct {
	result             checkout.ExpiryResult
	expireErr, nextErr error
	next               time.Duration
	active             bool
	nextCalls          int
}

func (f *fakeExpirer) ExpireDue(context.Context) (checkout.ExpiryResult, error) {
	return f.result, f.expireErr
}

func (f *fakeExpirer) NextExpiry(context.Context) (time.Duration, bool, error) {
	f.nextCalls++
	return f.next, f.active, f.nextErr
}

// One run of the hold-expiry job: the wait until the next expiry (kept
// within 1 s and 30 s by the runner), 30 s with no active hold, and
// holdExpiryRetry after a failure, which is returned for the runner to log
// at ERROR. One Info line when it expired something, even in a run that
// then failed; nothing otherwise.
// A run that reached its time limit after expiring holds is a backlog,
// not a failure (decided 2026-12-08): one Warn, no error (so no ERROR from
// the runner), and the next run after 1 s, not holdExpiryRetry. A run that
// reached it without expiring anything is stuck, and one where a hold
// failed needs looking at: errors, as before; and neither a run stopped by
// the shutdown (cancelled) nor one failed by another deadline while it
// still had time is a backlog.
func TestExpireHoldsBacklog(t *testing.T) {
	timedOut, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	shutdown, stop := context.WithCancel(context.Background())
	stop()
	limit := fmt.Errorf("hold expiry (stopped after expiring 7, 0 failed): %w", context.DeadlineExceeded)
	stopped := fmt.Errorf("hold expiry (stopped after expiring 7, 0 failed): %w", context.Canceled)
	limitAfterFailure := fmt.Errorf("hold expiry (stopped after expiring 7, 1 failed; first failure: %w): %w", errors.New("expire hold 3: boom"), context.DeadlineExceeded)
	tests := []struct {
		name     string
		ctx      context.Context
		expirer  fakeExpirer
		wantWait time.Duration
		wantErr  bool
		wantWarn bool
	}{
		{"time limit after expiring some", timedOut, fakeExpirer{result: checkout.ExpiryResult{Expired: 7, Tickets: 9}, expireErr: limit}, checkout.ExpiryMinWait, false, true},
		{"time limit, nothing expired", timedOut, fakeExpirer{expireErr: limit}, holdExpiryRetry, true, false},
		{"shutdown after expiring some", shutdown, fakeExpirer{result: checkout.ExpiryResult{Expired: 7}, expireErr: stopped}, holdExpiryRetry, true, false},
		// A hold failed before the time limit: an error naming it (logged at
		// ERROR by the runner), not a backlog (decided 2026-12-08).
		// Only skipped holds (their tickets locked past the lock timeout)
		// before the time limit: not hung (decided 2026-12-08), a Warn, and
		// the longer wait.
		{"time limit, only skipped", timedOut, fakeExpirer{result: checkout.ExpiryResult{Skipped: 7}, expireErr: limit}, holdExpirySkippedWait, false, true},
		{"time limit after a failure", timedOut, fakeExpirer{result: checkout.ExpiryResult{Expired: 7, Failed: 1}, expireErr: limitAfterFailure}, holdExpiryRetry, true, false},
		// Another deadline (pgx's connect timeout: Postgres unreachable)
		// while the run still has time: a failure, not a backlog.
		{"another deadline after expiring some", context.Background(), fakeExpirer{result: checkout.ExpiryResult{Expired: 7}, expireErr: limit}, holdExpiryRetry, true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			wait, err := expireHolds(tc.ctx, &tc.expirer)
			if wait != tc.wantWait || (err != nil) != tc.wantErr {
				t.Errorf("wait %s, error %v; want %s, error %v", wait, err, tc.wantWait, tc.wantErr)
			}
			text := logs.String()
			if warned := strings.Contains(text, "level=WARN") && strings.Contains(text, "time limit"); warned != tc.wantWarn {
				t.Errorf("log %q; want the time limit warning %v", text, tc.wantWarn)
			}
			if tc.wantWarn && (!strings.Contains(text, "=7") || !strings.Contains(text, "time_limit=1m0s")) {
				t.Errorf("log %q; want the count and the time limit", text)
			}
			if tc.expirer.nextCalls != 0 {
				t.Error("the next expiry was read after a run that didn't finish")
			}
			if tc.expirer.expireErr == limitAfterFailure && !strings.Contains(fmt.Sprint(err), "expire hold 3") {
				t.Errorf("error %v; want the first failure in it", err)
			}
		})
	}
}

// A hold skipped ExpirySkipWarnAfter runs in a row is reported in one Warn
// naming it (decided 2026-12-08), beside the run's Info line.
func TestExpireHoldsReportsStuckHolds(t *testing.T) {
	logs := captureLogs(t)
	e := &fakeExpirer{result: checkout.ExpiryResult{Expired: 1, Skipped: 2, Stuck: []int64{31, 32}}, next: time.Second, active: true}
	if _, err := expireHolds(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	text := logs.String()
	if strings.Count(text, "level=WARN") != 1 || !strings.Contains(text, "hold_ids=\"[31 32]\"") && !strings.Contains(text, "hold_ids=[31 32]") ||
		!strings.Contains(text, "runs_in_a_row=5") {
		t.Errorf("log %q; want one Warn naming holds 31 and 32", text)
	}
	if holdExpirySkippedWait != 5*time.Second {
		t.Errorf("the wait after only skips: %s; want 5s", holdExpirySkippedWait)
	}
}

// A run's time limit is the decided minute (4.8): each hold is one short
// transaction, so a run that long is a backlog or a hung query.
func TestHoldExpiryTimeLimit(t *testing.T) {
	if holdExpiryTimeout != time.Minute || holdExpiryRetry != 5*time.Second {
		t.Errorf("time limit %s, retry %s; want 1m, 5s", holdExpiryTimeout, holdExpiryRetry)
	}
}

func TestExpireHoldsWaitAndLogging(t *testing.T) {
	failure := errors.New("hold expiry (1 failed, 2 expired): boom")
	tests := []struct {
		name     string
		expirer  fakeExpirer
		wantWait time.Duration
		wantErr  error
		wantLog  string // "" = no line
	}{
		{"nothing due, next in 3s", fakeExpirer{next: 3 * time.Second, active: true}, 3 * time.Second, nil, ""},
		{"nothing active", fakeExpirer{}, checkout.ExpiryMaxWait, nil, ""},
		{"expired some, next due already", fakeExpirer{result: checkout.ExpiryResult{Expired: 2, Tickets: 5}, next: -time.Second, active: true},
			-time.Second, nil, "expired=2 tickets=5 failed=0 skipped=0"},
		// The only due holds skipped: they are still due, so the longer wait,
		// not 1 s (decided 2026-12-08).
		{"only skipped (lock timeout)", fakeExpirer{result: checkout.ExpiryResult{Skipped: 1}, next: -time.Second, active: true},
			holdExpirySkippedWait, nil, "expired=0 tickets=0 failed=0 skipped=1"},
		{"expired some, skipped one", fakeExpirer{result: checkout.ExpiryResult{Expired: 2, Tickets: 2, Skipped: 1}, next: -time.Second, active: true},
			-time.Second, nil, "expired=2 tickets=2 failed=0 skipped=1"},
		{"failed after expiring some", fakeExpirer{result: checkout.ExpiryResult{Expired: 2, Tickets: 3, Failed: 1}, expireErr: failure},
			holdExpiryRetry, failure, "expired=2 tickets=3 failed=1"},
		{"next expiry unreadable", fakeExpirer{nextErr: failure}, holdExpiryRetry, failure, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			wait, err := expireHolds(context.Background(), &tc.expirer)
			if wait != tc.wantWait || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) {
				t.Errorf("wait %s, error %v; want %s, %v", wait, err, tc.wantWait, tc.wantErr)
			}
			if tc.expirer.expireErr != nil && tc.expirer.nextCalls != 0 {
				t.Error("the next expiry was read after a failed run")
			}
			text := logs.String()
			if tc.wantLog == "" {
				if text != "" {
					t.Errorf("log %q; want nothing", text)
				}
				return
			}
			if strings.Count(text, "level=") != 1 || !strings.Contains(text, "level=INFO") || !strings.Contains(text, "job=hold-expiry") ||
				!strings.Contains(text, tc.wantLog) || !strings.Contains(text, "finished="+strconv.FormatBool(tc.wantErr == nil)) {
				t.Errorf("log %q; want one Info line with %s", text, tc.wantLog)
			}
		})
	}
}
