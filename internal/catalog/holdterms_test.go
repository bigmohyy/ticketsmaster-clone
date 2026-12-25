package catalog

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTerms is a HoldTermsReader with fixed answers, counting its calls.
type fakeTerms struct {
	rush   bool
	length time.Duration
	err    error
	calls  *int
}

func (f fakeTerms) HoldTerms(context.Context, int64) (bool, time.Duration, error) {
	*f.calls++
	return f.rush, f.length, f.err
}

// WithHoldTerms adds the terms to the event's data. A draft gets none
// and a cancelled event zero terms, neither with a lookup. A failed lookup
// leaves the terms unknown (nil), the page still served, and is logged at
// most once per 10 s (decided 2026-12-08); a failed event read is passed
// on.
func TestWithHoldTerms(t *testing.T) {
	ctx := context.Background()
	published := fakeEvents{data: EventData{Event: Event{ID: 1, Status: "published"}}}
	calls := 0

	data, err := WithHoldTerms(published, fakeTerms{rush: true, length: 5 * time.Minute, calls: &calls}).EventData(ctx, 1)
	if err != nil || data.HoldTerms == nil || *data.HoldTerms != (HoldTerms{Rush: true, Duration: 5 * time.Minute}) || data.Event.ID != 1 {
		t.Errorf("published: %+v, %v; want the event with rush, 5m", data, err)
	}

	for status, want := range map[string]*HoldTerms{"draft": nil, "cancelled": {}, "postponed": {}} {
		events := fakeEvents{data: EventData{Event: Event{ID: 2, Status: status}}}
		calls = 0
		data, err := WithHoldTerms(events, fakeTerms{rush: true, calls: &calls}).EventData(ctx, 2)
		if err != nil || calls != 0 || (want == nil) != (data.HoldTerms == nil) || (want != nil && *data.HoldTerms != *want) {
			t.Errorf("%s: %+v, %v, %d lookups; want %+v, no lookup", status, data.HoldTerms, err, calls, want)
		}
	}

	logs := captureCatalogLogs(t)
	failing := WithHoldTerms(published, fakeTerms{err: errors.New("postgres down"), calls: &calls})
	for range 3 {
		data, err := failing.EventData(ctx, 1)
		if err != nil || data.HoldTerms != nil || data.Event.ID != 1 {
			t.Fatalf("a failed lookup: %+v, %v; want the event, terms unknown", data, err)
		}
	}
	if n := strings.Count(logs.String(), "hold terms lookup failed"); n != 1 {
		t.Errorf("%d warnings for 3 failed lookups within 10 s; want 1", n)
	}

	calls = 0
	if _, err := WithHoldTerms(fakeEvents{err: errEventNotFound}, fakeTerms{calls: &calls}).EventData(ctx, 9); !errors.Is(err, errEventNotFound) || calls != 0 {
		t.Errorf("missing event: %v, %d lookups; want not found, no lookup", err, calls)
	}
}

// captureCatalogLogs sends the default logger to a buffer for the test.
func captureCatalogLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &logs
}

// Every failed lookup is logged except a cancelled load's (every waiting
// request left): a deadline is logged like any other failure.
func TestWithHoldTermsLogsAllButCancel(t *testing.T) {
	published := fakeEvents{data: EventData{Event: Event{ID: 1, Status: "published"}}}
	calls := 0
	for _, tc := range []struct {
		name    string
		err     error
		cancel  bool
		wantLog bool
	}{
		{"deadline", context.DeadlineExceeded, false, true},
		{"wrapped deadline", errors.Join(errors.New("query"), context.DeadlineExceeded), false, true},
		{"cancelled error", context.Canceled, false, false},
		{"cancelled load", errors.New("conn closed"), true, false},
	} {
		logs := captureCatalogLogs(t)
		ctx, cancel := context.WithCancel(context.Background())
		if tc.cancel {
			cancel()
		}
		data, err := WithHoldTerms(published, fakeTerms{err: tc.err, calls: &calls}).EventData(ctx, 1)
		cancel()
		if err != nil || data.HoldTerms != nil {
			t.Errorf("%s: %+v, %v; want the event, terms unknown", tc.name, data.HoldTerms, err)
		}
		if got := strings.Contains(logs.String(), "hold terms lookup failed"); got != tc.wantLog {
			t.Errorf("%s: logged %v; want %v", tc.name, got, tc.wantLog)
		}
	}
}

// slowTerms answers only when its context ends, counting its calls.
type slowTerms struct{ calls *atomic.Int32 }

func (s slowTerms) HoldTerms(ctx context.Context, _ int64) (bool, time.Duration, error) {
	s.calls.Add(1)
	<-ctx.Done()
	return false, 0, ctx.Err()
}

// A lookup still running at the load's deadline fails with it: the page is
// served with null terms instead of the 503 timeout, logged, and kept for
// the micro-cache's second like any load (decided 2026-12-08).
func TestHoldTermsPastTheLoadDeadline(t *testing.T) {
	logs := captureCatalogLogs(t)
	var calls atomic.Int32
	published := fakeEvents{data: EventData{Event: Event{ID: 1, Status: "published"}}}
	c, clock := newMicroTest(WithHoldTerms(published, slowTerms{calls: &calls}))
	c.loadTimeout = 50 * time.Millisecond

	for range 2 {
		data, err := c.EventData(context.Background(), 1)
		if err != nil || data.Event.ID != 1 || data.HoldTerms != nil {
			t.Fatalf("past the deadline: %+v, %v; want the event with null terms, no error", data, err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d lookups within the second; want 1 (the null terms kept)", n)
	}
	if !strings.Contains(logs.String(), "hold terms lookup failed") {
		t.Errorf("log %q; want the deadline logged", logs.String())
	}
	clock.advance(EventMicroCacheTTL)
	if _, err := c.EventData(context.Background(), 1); err != nil || calls.Load() != 2 {
		t.Errorf("a second later: %v, %d lookups; want loaded again", err, calls.Load())
	}
}
