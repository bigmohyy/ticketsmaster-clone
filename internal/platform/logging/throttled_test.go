package logging

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// A Throttled log writes the first line, counts the ones within every
// after it, and writes the next one after every with the count; Error
// writes at ERROR, sharing the same throttle.
func TestThrottled(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	clock := time.Unix(0, 0)
	l := NewThrottled(ThrottleEvery, func() time.Time { return clock })
	ctx := context.Background()
	for range 4 {
		l.Warn(ctx, "redis down", "op", "get")
	}
	if n := strings.Count(buf.String(), "redis down"); n != 1 || !strings.Contains(buf.String(), "skipped=0") {
		t.Fatalf("log %q; want one line, skipped=0", buf.String())
	}
	clock = clock.Add(ThrottleEvery - time.Nanosecond)
	l.Warn(ctx, "redis down")
	if n := strings.Count(buf.String(), "redis down"); n != 1 {
		t.Errorf("%d lines just before every; want 1", n)
	}
	clock = clock.Add(time.Nanosecond)
	l.Error(ctx, "redis down")
	if text := buf.String(); strings.Count(text, "redis down") != 2 || !strings.Contains(text, "level=ERROR") || !strings.Contains(text, "skipped=4") {
		t.Errorf("log %q; want a second line at ERROR with skipped=4", text)
	}
}

// Many goroutines failing at once (an outage under load) still get one
// line per interval, the others counted: run under -race, it also proves
// the counting is safe.
func TestThrottledConcurrent(t *testing.T) {
	var mu sync.Mutex
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	var clockMu sync.Mutex
	clock := time.Unix(0, 0)
	now := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	l := NewThrottled(ThrottleEvery, now)
	const n = 50
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() { l.Warn(context.Background(), "redis down") })
	}
	wg.Wait()

	clockMu.Lock()
	clock = clock.Add(ThrottleEvery)
	clockMu.Unlock()
	l.Warn(context.Background(), "redis down")
	mu.Lock()
	text := buf.String()
	mu.Unlock()
	if strings.Count(text, "redis down") != 2 || !strings.Contains(text, "skipped="+itoa(n-1)) {
		t.Errorf("log %q; want one line for the %d at once, then one with skipped=%d", text, n, n-1)
	}
}

// lockedWriter serializes writes to w.
type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func itoa(n int) string { return strconv.Itoa(n) }
