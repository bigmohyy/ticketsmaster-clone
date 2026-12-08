package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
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

var errDown = &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}

// trip opens b with failureThreshold failures at once.
func trip(b *breaker) {
	for range failureThreshold {
		b.record(context.Background(), false, failed, errDown)
	}
}

// It opens only at the third failure within a second (decided 2026-12-08,
// after review): two failures, or three spread over more than a second,
// leave it closed.
func TestBreakerOpensAtThreeFailuresWithinASecond(t *testing.T) {
	captureLog(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	b := newBreaker(clock.now)
	ctx := context.Background()
	closed := func(step string) {
		t.Helper()
		if ok, _ := b.allow(); !ok {
			t.Fatalf("%s: open; want closed", step)
		}
	}

	b.record(ctx, false, failed, errDown)
	b.record(ctx, false, failed, errDown)
	closed("two failures")
	clock.add(failureWindow + time.Millisecond)
	b.record(ctx, false, failed, errDown)
	closed("the third more than a second after the first")
	clock.add(500 * time.Millisecond)
	b.record(ctx, false, failed, errDown)
	closed("three failures, only two within the last second")
	b.record(ctx, false, failed, errDown)
	if ok, _ := b.allow(); ok {
		t.Fatal("three failures within a second: still closed; want open")
	}
}

// The window is the decided 1 s, the count 3 (2026-12-08, after review):
// three failures exactly a second apart, first to last, still open it; a
// nanosecond more and they don't.
func TestBreakerFailureWindowIsOneSecond(t *testing.T) {
	if failureThreshold != 3 || failureWindow != time.Second {
		t.Fatalf("threshold %d within %s; want the decided 3 within 1s", failureThreshold, failureWindow)
	}
	captureLog(t)
	ctx := context.Background()
	for _, tc := range []struct {
		spread   time.Duration
		wantOpen bool
	}{{time.Second, true}, {time.Second + time.Nanosecond, false}} {
		clock := &fakeClock{t: time.Unix(1000, 0)}
		b := newBreaker(clock.now)
		b.record(ctx, false, failed, errDown)
		clock.add(tc.spread / 2)
		b.record(ctx, false, failed, errDown)
		clock.add(tc.spread - tc.spread/2)
		b.record(ctx, false, failed, errDown)
		if ok, _ := b.allow(); ok == tc.wantOpen {
			t.Errorf("three failures within %s: open %v; want %v", tc.spread, !ok, tc.wantOpen)
		}
	}
}

// The whole cycle: a failure opens it (three, in fact), calls are skipped
// for the cool-down (to the nanosecond), then one probe while the others
// are still skipped; a failed probe opens it again at once, for another
// cool-down; a probe ending with the caller's cancellation lets the next
// call probe; an answer closes it.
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
	trip(b)
	expect("just opened", false, false)
	clock.add(coolDown - time.Nanosecond)
	expect("a nanosecond before the cool-down ends", false, false)
	clock.add(time.Nanosecond)
	expect("the cool-down over: the probe", true, true)
	expect("while the probe runs", false, false)

	b.record(ctx, true, failed, errDown)
	expect("the probe failed: open again at once", false, false)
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
		t.Errorf("%d opening lines; want 1\n%s", n, text)
	}
	if n := strings.Count(text, "cache redis is back"); n != 1 || !strings.Contains(text, "calls_not_sent=5") {
		t.Errorf("want one closing line with calls_not_sent=5\n%s", text)
	}
	if strings.Contains(text, "calls_skipped") {
		t.Errorf("the old field name, easy to confuse with the throttle's skipped\n%s", text)
	}
}

// The opening line is always written, even for a second outage within the
// throttle's 10 s; the lines while it stays open are throttled, with the
// calls not sent so far.
func TestBreakerLogs(t *testing.T) {
	logs := captureLog(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	b := newBreaker(clock.now)
	ctx := context.Background()
	trip(b)
	for range 2 { // two probes, at 5 s and 10 s, each failing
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
	if n := strings.Count(text, "cache redis still unavailable"); n != 1 {
		t.Errorf("%d still-open lines over 10 s; want 1 (the second is within 10 s of the first: throttled)\n%s", n, text)
	}
	if !strings.Contains(text, "calls_not_sent=4") || !strings.Contains(text, "down_for=5s") {
		t.Errorf("want the still-open line with calls_not_sent=4, down_for=5s\n%s", text)
	}

	b.record(ctx, false, answered, nil)
	trip(b)
	if n := strings.Count(logs.String(), "cache redis unavailable;"); n != 2 {
		t.Errorf("%d opening lines for two outages within 10 s; want 2 (never throttled)\n%s", n, logs.String())
	}
}

// replyError is an error reply from Redis (go-redis's redis.Error).
type replyError string

func (e replyError) Error() string { return string(e) }
func (replyError) RedisError()     {}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// Each kind of error counts as what it says about Redis.
func TestClassify(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	live := context.Background()
	dialFailed := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	tests := []struct {
		name   string
		ctx    context.Context
		budget time.Duration
		err    error
		want   outcome
	}{
		{"success", live, opTimeout, nil, answered},
		{"a miss", live, opTimeout, redis.Nil, answered},
		{"an ordinary error reply", live, opTimeout, fmt.Errorf("x: %w", replyError("WRONGTYPE Operation against a key")), answered},
		{"LOADING", live, opTimeout, replyError("LOADING Redis is loading the dataset in memory"), failed},
		{"MASTERDOWN", live, opTimeout, replyError("MASTERDOWN Link with MASTER is down"), failed},
		{"READONLY", live, opTimeout, replyError("READONLY You can't write against a read only replica."), failed},
		{"OOM", live, opTimeout, replyError("OOM command not allowed when used memory > 'maxmemory'."), failed},
		{"max clients", live, opTimeout, replyError("ERR max number of clients reached"), failed},
		{"a reply that only mentions LOADING", live, opTimeout, replyError("ERR unknown command 'LOADING '"), answered},
		{"a read timeout", live, opTimeout, fmt.Errorf("x: %w", os.ErrDeadlineExceeded), failed},
		{"a network timeout", live, opTimeout, &net.OpError{Op: "read", Err: timeoutError{}}, failed},
		{"connection reset", live, opTimeout, errDown, failed},
		{"closed by the server", live, opTimeout, io.EOF, failed},
		{"cut mid-answer", live, opTimeout, io.ErrUnexpectedEOF, failed},
		{"the pool's timeout", live, opTimeout, redis.ErrPoolTimeout, neither},
		{"the pool exhausted", live, opTimeout, redis.ErrPoolExhausted, neither},
		{"a deadline before a connection", live, opTimeout, context.DeadlineExceeded, neither},
		{"a dial error (dialHook counted it)", live, opTimeout, dialFailed, neither},
		{"the caller cancelled", cancelled, opTimeout, context.Canceled, neither},
		{"the caller cancelled, a network error", cancelled, opTimeout, errDown, neither},
		{"a read timeout, little left", live, 10 * time.Millisecond, os.ErrDeadlineExceeded, neither},
		{"a read timeout with exactly the minimum", live, minBlameBudget, os.ErrDeadlineExceeded, failed},
		{"the client closed", live, opTimeout, redis.ErrClosed, neither},
		{"anything else", live, opTimeout, errors.New("strange"), neither},
	}
	for _, tt := range tests {
		if got := classify(tt.ctx, tt.budget, tt.err); got != tt.want {
			t.Errorf("%s: %d; want %d", tt.name, got, tt.want)
		}
	}
}

type dialOK struct{}

// Every failed dial counts once, through the hook, unless its caller
// cancelled it or left it too little time; a dial that works counts as
// nothing (a connection is not yet an answer).
func TestDialHookCountsFailedDials(t *testing.T) {
	captureLog(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	b := newBreaker(clock.now)
	refused := errors.New("connection refused")
	dial := dialHook{b}.DialHook(func(ctx context.Context, _, _ string) (net.Conn, error) {
		if ctx.Value(dialOK{}) != nil {
			return nil, nil
		}
		return nil, refused
	})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	short, cancelShort := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelShort()
	for _, ctx := range []context.Context{cancelled, short, short, context.WithValue(context.Background(), dialOK{}, true)} {
		_, _ = dial(ctx, "tcp", "x")
	}
	if ok, _ := b.allow(); !ok {
		t.Fatal("dials cancelled, short or successful opened it")
	}
	for range failureThreshold {
		if _, err := dial(context.Background(), "tcp", "x"); !errors.Is(err, refused) {
			t.Fatalf("the hook changed the dial's error: %v", err)
		}
	}
	if ok, _ := b.allow(); ok {
		t.Error("three failed dials within a second: closed; want open")
	}
}

// A panic in a call can't leave the probe slot taken (which would keep the
// breaker open for good): the outcome is recorded in a defer, as neither,
// and the next call probes.
func TestPanicInTheProbeFreesIt(t *testing.T) {
	captureLog(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	r := &Redis{breaker: newBreaker(clock.now)}
	trip(r.breaker)
	clock.add(coolDown)
	func() {
		defer func() { _ = recover() }()
		_ = r.call(context.Background(), opTimeout, "test", func(context.Context) error { panic("boom") })
	}()
	if ok, probe := r.breaker.allow(); !ok || !probe {
		t.Errorf("after a panicking probe: allow %v, probe %v; want the next call to probe", ok, probe)
	}
}

// A call on a BypassBreaker context runs while the breaker is open, and
// doesn't close it by succeeding (nor open it by failing).
func TestBypassBreaker(t *testing.T) {
	captureLog(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	r := &Redis{breaker: newBreaker(clock.now)}
	trip(r.breaker)
	ran := 0
	ok := func(context.Context) error { ran++; return nil }
	if err := r.call(context.Background(), opTimeout, "test", ok); !errors.Is(err, ErrSkipped) {
		t.Fatalf("a normal call while open: %v; want skipped", err)
	}
	if err := r.call(BypassBreaker(context.Background()), opTimeout, "test", ok); err != nil || ran != 1 {
		t.Fatalf("a bypassing call while open: %v, ran %d; want it run", err, ran)
	}
	if !r.breaker.open {
		t.Error("a bypassing call closed the breaker")
	}
	r.breaker.record(context.Background(), false, answered, nil)
	for range failureThreshold {
		_ = r.call(BypassBreaker(context.Background()), opTimeout, "test", func(context.Context) error { return errDown })
	}
	if r.breaker.open {
		t.Error("failing bypassing calls opened the breaker")
	}
}

// Many calls at once (under -race): while open, every call is skipped and
// counted; when the cool-down ends, exactly one of them probes; failures
// and answers arriving together leave it in a valid state.
func TestBreakerConcurrent(t *testing.T) {
	captureLog(t)
	clock := &fakeClock{t: time.Unix(1000, 0)}
	b := newBreaker(clock.now)
	ctx := context.Background()
	trip(b)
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
	notSent := b.notSent
	b.mu.Unlock()
	if notSent != n-1 {
		t.Errorf("%d counted as not sent; want %d", notSent, n-1)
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
