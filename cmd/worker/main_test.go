package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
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
