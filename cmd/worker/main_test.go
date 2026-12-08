package main

import (
	"bytes"
	"context"
	"errors"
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
			-time.Second, nil, "expired=2 tickets=5 failed=0"},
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
