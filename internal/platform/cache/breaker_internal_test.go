package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// fakeClock is a clock the test moves by hand, safe for concurrent use.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// captureLog sends the default logger to a buffer for the test.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

var errDown = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}

// The whole cycle: closed, a failure opens it, calls are skipped for the
// cool-down (to the nanosecond), then one probe while the others are still
// skipped; a failed probe opens it for another cool-down, a probe ending
// with the caller's cancellation lets the next call probe, an answer closes
// it.
func TestBreakerCycle(t *testing.T) {
	logs := captureLog(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	b := newBreaker(clock.now)
	ctx := context.Background()
	expect := func(step string, wantOK, wantProbe bool) {
		t.Helper()
		if ok, probe := b.allow(); ok != wantOK || probe != wantProbe {
			t.Fatalf("%s: allow = %v, probe %v; want %v, %v", step, ok, probe, wantOK, wantProbe)
		}
	}

	expect("closed", true, false)
	b.record(ctx, false, failed, errDown)
	expect("just opened", false, false)
	clock.add(coolDown - time.Nanosecond)
	expect("a nanosecond before the cool-down ends", false, false)
	clock.add(time.Nanosecond)
	expect("the cool-down over: the probe", true, true)
	expect("while the probe runs", false, false)

	b.record(ctx, true, failed, errDown)
	expect("the probe failed: open again", false, false)
	clock.add(coolDown - time.Nanosecond)
	expect("still in the second cool-down", false, false)
	clock.add(time.Nanosecond)
	expect("the second probe", true, true)

	b.record(ctx, true, neither, context.Canceled)
	expect("the probe's caller left: the next call probes", true, true)

	b.record(ctx, true, answered, nil)
	expect("closed again", true, false)
	expect("still closed", true, false)

	text := logs.String()
	if n := strings.Count(text, "cache redis unavailable"); n != 1 {
		t.Errorf("%d open lines; want 1 (the second within 10 s is throttled)\n%s", n, text)
	}
	if !strings.Contains(text, "cache redis is back") || !strings.Contains(text, "calls_skipped=5") {
		t.Errorf("want one closing line with calls_skipped=5\n%s", text)
	}
	if n := strings.Count(text, "cache redis is back"); n != 1 {
		t.Errorf("%d closing lines; want 1", n)
	}
}

// Every 10 s of an outage gets one line, with the calls skipped so far.
func TestBreakerLogsTheOutageThrottled(t *testing.T) {
	logs := captureLog(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	b := newBreaker(clock.now)
	ctx := context.Background()
	b.record(ctx, false, failed, errDown)
	for range 3 { // three probes over 15 s, each failing
		for range 4 {
			b.allow()
		}
		clock.add(coolDown)
		if _, probe := b.allow(); !probe {
			t.Fatal("no probe after the cool-down")
		}
		b.record(ctx, true, failed, errDown)
	}
	text := logs.String()
	if n := strings.Count(text, "cache redis unavailable"); n != 2 {
		t.Errorf("%d lines over 15 s; want 2 (at 0 s and 10 s)\n%s", n, text)
	}
	if !strings.Contains(text, "calls_skipped=8") || !strings.Contains(text, "down_for=10s") {
		t.Errorf("want the 10 s line with calls_skipped=8, down_for=10s\n%s", text)
	}
	if strings.Contains(text, "cache redis is back") {
		t.Errorf("a closing line while still down\n%s", text)
	}
}

// replyError is an error reply from Redis (go-redis's redis.Error).
type replyError string

func (e replyError) Error() string { return string(e) }
func (replyError) RedisError()     {}

// Each kind of error counts as what it says about Redis.
func TestClassify(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	live := context.Background()
	tests := []struct {
		name   string
		ctx    context.Context
		budget time.Duration
		err    error
		want   outcome
	}{
		{"success", live, opTimeout, nil, answered},
		{"a miss", live, opTimeout, redis.Nil, answered},
		{"an error reply", live, opTimeout, fmt.Errorf("x: %w", replyError("OOM command not allowed")), answered},
		{"our deadline", live, opTimeout, context.DeadlineExceeded, failed},
		{"a network timeout", live, opTimeout, &net.OpError{Op: "read", Err: timeoutError{}}, failed},
		{"connection refused", live, opTimeout, errDown, failed},
		{"closed by the server", live, opTimeout, io.EOF, failed},
		{"cut mid-answer", live, opTimeout, io.ErrUnexpectedEOF, failed},
		{"no free connection", live, opTimeout, redis.ErrPoolTimeout, failed},
		{"the caller cancelled", cancelled, opTimeout, context.Canceled, neither},
		{"the caller cancelled, a network error", cancelled, opTimeout, errDown, neither},
		{"the caller's deadline, little left", live, 10 * time.Millisecond, context.DeadlineExceeded, neither},
		{"a deadline with exactly the minimum", live, minBlameBudget, context.DeadlineExceeded, failed},
		{"the client closed", live, opTimeout, redis.ErrClosed, neither},
		{"anything else", live, opTimeout, errors.New("strange"), neither},
	}
	for _, tt := range tests {
		if got := classify(tt.ctx, tt.budget, tt.err); got != tt.want {
			t.Errorf("%s: %d; want %d", tt.name, got, tt.want)
		}
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// Many calls at once (under -race): while open, every call is skipped and
// counted; when the cool-down ends, exactly one of them probes; failures
// and answers arriving together leave it in a valid state.
func TestBreakerConcurrent(t *testing.T) {
	captureLog(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	b := newBreaker(clock.now)
	ctx := context.Background()
	b.record(ctx, false, failed, errDown)
	clock.add(coolDown)

	const n = 200
	var probes, allowed atomic.Int64
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			ok, probe := b.allow()
			if ok {
				allowed.Add(1)
			}
			if probe {
				probes.Add(1)
			}
		})
	}
	wg.Wait()
	if probes.Load() != 1 || allowed.Load() != 1 {
		t.Fatalf("%d probes, %d allowed out of %d; want exactly one", probes.Load(), allowed.Load(), n)
	}
	b.mu.Lock()
	skipped := b.skipped
	b.mu.Unlock()
	if skipped != n-1 {
		t.Errorf("%d counted as skipped; want %d", skipped, n-1)
	}

	for i := range n {
		wg.Go(func() {
			switch i % 3 {
			case 0:
				b.record(ctx, false, failed, errDown)
			case 1:
				b.record(ctx, false, answered, nil)
			default:
				b.allow()
			}
		})
	}
	wg.Wait()
	b.record(ctx, false, answered, nil)
	if ok, probe := b.allow(); !ok || probe {
		t.Errorf("after a final answer: allow %v, probe %v; want closed", ok, probe)
	}
}
