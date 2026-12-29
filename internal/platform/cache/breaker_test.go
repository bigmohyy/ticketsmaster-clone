package cache_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

// switchableProxy forwards connections to the Redis in REDIS_URL until
// stop: then it cuts every open connection and leaves new ones unanswered
// (a stuck Redis: each call waits its full deadline); start forwards again.
// It skips the test without REDIS_URL.
type switchableProxy struct {
	target string

	mu      sync.Mutex
	stopped bool
	conns   []net.Conn
}

func newSwitchableProxy(t *testing.T) (*switchableProxy, string) {
	t.Helper()
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		t.Skip("REDIS_URL not set")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &switchableProxy{target: u.Host}
	t.Cleanup(func() { ln.Close(); p.stop() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(conn)
		}
	}()
	u.Host = ln.Addr().String()
	return p, u.String()
}

func (p *switchableProxy) serve(client net.Conn) {
	p.mu.Lock()
	stopped := p.stopped
	p.conns = append(p.conns, client)
	p.mu.Unlock()
	if stopped {
		_, _ = io.Copy(io.Discard, client) // never answers
		client.Close()
		return
	}
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		client.Close()
		return
	}
	p.mu.Lock()
	p.conns = append(p.conns, server)
	p.mu.Unlock()
	go func() { _, _ = io.Copy(server, client); server.Close() }()
	_, _ = io.Copy(client, server)
	client.Close()
}

// stop cuts the open connections; new ones get no answer.
func (p *switchableProxy) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

func (p *switchableProxy) start() {
	p.mu.Lock()
	p.stopped = false
	p.mu.Unlock()
}

// frozenClock is a breaker clock that stands still: every failure falls
// in the same window, and the cool-down never ends.
func frozenClock() func() time.Time {
	t0 := time.Now()
	return func() time.Time { return t0 }
}

// countingHook counts the commands a client sends (pipelines once).
type countingHook struct{ sent atomic.Int64 }

func (h *countingHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *countingHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.sent.Add(1)
		return next(ctx, cmd)
	}
}

func (h *countingHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.sent.Add(1)
		return next(ctx, cmds)
	}
}

func uniqueKey(name string) string {
	return "test:cache:breaker:" + name + ":" + strconv.FormatInt(time.Now().UnixNano(), 36) + strconv.FormatUint(rand.Uint64(), 36)
}

// End to end against a real Redis that goes away and comes back: the
// first failing call waits its deadline and opens the breaker; every data
// call after it fails at once with ErrSkipped for the cool-down; then one
// probe waits again and, Redis still down, opens it for another
// cool-down; once Redis is back, the next probe succeeds and calls work
// again.
func TestBreakerSkipsCallsWhileRedisIsDown(t *testing.T) {
	proxy, redisURL := newSwitchableProxy(t)
	// The tests' budget instead of the program's 200 ms: the bypassing Set
	// after Redis is back dials again, which took longer than 200 ms under
	// the full suite's load (the flaky tests' round).
	const callTimeout = 2 * time.Second
	c, err := cache.NewRedis(redisURL, cache.WithCallTimeout(callTimeout))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var clockMu sync.Mutex
	clock := time.Now()
	cache.SetBreakerClock(c, func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock })
	sent := &countingHook{}
	c.AddHook(sent)
	advance := func(d time.Duration) { clockMu.Lock(); clock = clock.Add(d); clockMu.Unlock() }
	ctx := context.Background()
	key := uniqueKey("cycle")
	if err := cache.WarmUp(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, key, []byte("v"), time.Minute); err != nil {
		t.Fatalf("Set while Redis is up: %v", err)
	}

	proxy.stop()
	start := time.Now()
	for i := range 3 {
		if _, _, err := c.Get(ctx, key); err == nil || errors.Is(err, cache.ErrSkipped) {
			t.Fatalf("Get %d after the outage: %v; want a real failure", i+1, err)
		}
		if open := cache.BreakerOpen(c); open != (i == 2) {
			t.Fatalf("after %d failures: open %v; want open only at the third", i+1, open)
		}
	}
	t.Logf("the three failures took %s", time.Since(start))

	calls := map[string]func() error{
		"Get":     func() error { _, _, err := c.Get(ctx, key); return err },
		"Set":     func() error { return c.Set(ctx, key, []byte("v"), time.Minute) },
		"SetNX":   func() error { _, err := c.SetNX(ctx, key, []byte("v"), time.Minute); return err },
		"SetMany": func() error { return c.SetMany(ctx, map[string][]byte{key: []byte("v")}, time.Minute) },
		"Delete":  func() error { return c.Delete(ctx, key) },
		"TTL":     func() error { _, _, err := c.TTL(ctx, key); return err },
		"CountDistinct": func() error {
			_, _, _, err := c.CountDistinct(ctx, key+":hll", "1", time.Minute, key)
			return err
		},
	}
	// Skipped means never sent: counted, not timed (a 20 ms bound failed on
	// a machine running the whole suite, the flaky tests' round).
	before := sent.sent.Load()
	for name, call := range calls {
		if err := call(); !errors.Is(err, cache.ErrSkipped) {
			t.Errorf("%s while open: %v; want ErrSkipped", name, err)
		}
	}
	if n := sent.sent.Load() - before; n != 0 {
		t.Errorf("%d commands sent to Redis while open; want none", n)
	}
	// What a skipped read returns is a failed read's: no value, not found.
	if v, found, err := c.Get(ctx, key); v != nil || found || err == nil {
		t.Errorf("skipped Get = %q, %v, %v; want nil, false, an error", v, found, err)
	}

	advance(cache.CoolDown)
	start = time.Now()
	if _, _, err := c.Get(ctx, key); err == nil || errors.Is(err, cache.ErrSkipped) {
		t.Fatalf("the probe: %v; want a real failure (Redis still down)", err)
	}
	if took := time.Since(start); took < callTimeout*3/4 {
		t.Errorf("the probe took %s; want it to have tried Redis (about its %s)", took, callTimeout)
	}
	if _, _, err := c.Get(ctx, key); !errors.Is(err, cache.ErrSkipped) {
		t.Errorf("after a failed probe: %v; want skipped again", err)
	}

	proxy.start()
	// The session cache's markers bypass the breaker (decided 2026-12-08):
	// they reach Redis while every other call is skipped, and leave it
	// open.
	if err := c.Set(cache.BypassBreaker(ctx), key, []byte("v"), time.Minute); err != nil {
		t.Errorf("a bypassing Set while open, Redis back: %v; want it written", err)
	}
	if !cache.BreakerOpen(c) {
		t.Error("a bypassing call closed the breaker")
	}
	advance(cache.CoolDown - time.Millisecond)
	if _, _, err := c.Get(ctx, key); !errors.Is(err, cache.ErrSkipped) {
		t.Errorf("Redis back but the cool-down not over: %v; want skipped", err)
	}
	advance(time.Millisecond)
	if v, found, err := c.Get(ctx, key); err != nil || !found || string(v) != "v" {
		t.Fatalf("the probe with Redis back: %q, %v, %v; want the value", v, found, err)
	}
	if cache.BreakerOpen(c) {
		t.Error("the breaker is still open after a successful probe")
	}
	// For metrics: one opening for the whole outage (a failed probe keeps
	// it open), and every call skipped while open: the seven calls, the
	// skipped Get, the one after the failed probe and the one before the
	// cool-down ended. Probes and bypassing calls were sent.
	if got, want := c.BreakerStats(), (cache.BreakerStats{Openings: 1, Skipped: uint64(len(calls)) + 3}); got != want {
		t.Errorf("BreakerStats = %+v, want %+v", got, want)
	}
	if err := c.Delete(ctx, key); err != nil {
		t.Errorf("Delete once closed: %v", err)
	}
}

// replyingServer is a fake Redis answering every command with reply (a
// RESP line, "-LOADING ..." say), but the connection's setup: HELLO is
// refused, so go-redis falls back to RESP2, and CLIENT gets +OK.
func replyingServer(t *testing.T, reply string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					cmd, err := readCommand(r)
					if err != nil {
						return
					}
					answer := reply
					switch strings.ToUpper(cmd) {
					case "HELLO":
						answer = "-ERR unknown command 'HELLO'"
					case "CLIENT":
						answer = "+OK"
					}
					if _, err := conn.Write([]byte(answer + "\r\n")); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// readCommand reads one RESP array of bulk strings and returns its first
// element, the command's name.
func readCommand(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "*")))
	if err != nil {
		return "", err
	}
	var name string
	for i := range n {
		if _, err := r.ReadString('\n'); err != nil { // $len
			return "", err
		}
		arg, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		if i == 0 {
			name = strings.TrimSpace(arg)
		}
	}
	return name, nil
}

// Error replies by which Redis says it can't serve open the breaker, as
// go-redis really returns them (its own typed errors, through the real
// client): three in a second, like any failure. Any other reply is an
// answer. The breaker's clock stands still, so the three always fall in
// its 1 s window, however slowly a loaded machine runs them (the flaky
// tests' round, 2026-12-29).
func TestCannotServeRepliesOpenTheBreaker(t *testing.T) {
	for reply, wantOpen := range map[string]bool{
		"-LOADING Redis is loading the dataset in memory":                                   true,
		"-MASTERDOWN Link with MASTER is down and replica-serve-stale-data is set to 'no'.": true,
		"-READONLY You can't write against a read only replica.":                            true,
		"-OOM command not allowed when used memory > 'maxmemory'.":                          true,
		"-ERR max number of clients reached":                                                true,
		"-WRONGTYPE Operation against a key holding the wrong kind of value":                false,
		"-ERR unknown command": false,
	} {
		c, err := cache.NewRedis("redis://" + replyingServer(t, reply) + "/0")
		if err != nil {
			t.Fatal(err)
		}
		cache.SetBreakerClock(c, frozenClock())
		for range 3 {
			if _, _, err := c.Get(context.Background(), "k"); err == nil || errors.Is(err, cache.ErrSkipped) {
				t.Fatalf("%s: Get = %v; want the reply as an error", reply, err)
			}
		}
		if open := cache.BreakerOpen(c); open != wantOpen {
			t.Errorf("%s three times: open %v; want %v", reply, open, wantOpen)
		}
		_ = c.Close()
	}
}

// A miss is an answer, never a failure: it doesn't open the breaker, and a
// miss as the probe closes it.
func TestBreakerMissIsNotAFailure(t *testing.T) {
	c := newTestRedis(t)
	ctx := context.Background()
	for range 3 {
		if _, found, err := c.Get(ctx, uniqueKey("miss")); err != nil || found {
			t.Fatalf("Get of a missing key: found %v, %v", found, err)
		}
	}
	if _, found, err := c.TTL(ctx, uniqueKey("miss")); err != nil || found {
		t.Fatalf("TTL of a missing key: found %v, %v", found, err)
	}
	if cache.BreakerOpen(c) {
		t.Error("misses opened the breaker")
	}
}

// The caller leaving (its context cancelled during the call, or before it)
// is not Redis's fault: the breaker stays closed, and the next call still
// goes to Redis.
func TestBreakerCallerCancelIsNotAFailure(t *testing.T) {
	// A 2 s call budget, so "its own short deadline" (10 ms) and the
	// client's are far apart: a 100 ms bound against the program's 200 ms
	// failed under the full suite's load (the flaky tests' round).
	c, err := cache.NewRedis("redis://"+silentServer(t)+"/0", cache.WithCallTimeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cache.SetBreakerClock(c, frozenClock())

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	// go-redis notices the cancellation only at its read deadline, and
	// reports an i/o timeout: what counts is that the caller's context was
	// cancelled by then.
	if _, _, err := c.Get(ctx, "k"); err == nil {
		t.Fatal("Get cancelled during the call: no error")
	}
	if _, _, err := c.Get(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get with a cancelled context: %v; want context.Canceled", err)
	}
	// A caller deadline with too little left (a request at its end) neither.
	short, cancelShort := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelShort()
	start := time.Now()
	if _, _, err := c.Get(short, "k"); err == nil {
		t.Fatal("Get with 10ms left: no error")
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("Get with 10ms left took %s; want its own short deadline, not the client's 2 s", took)
	}
	if cache.BreakerOpen(c) {
		t.Fatal("the caller's own cancellation or short deadline opened the breaker")
	}
	// Yet three full calls that time out do open it.
	openBreaker(t, c)
}

// Ping is a check (/readyz): it asks Redis even while the breaker is open,
// so readiness reports what Redis does now, and it doesn't close it.
func TestPingBypassesTheBreaker(t *testing.T) {
	c, err := cache.NewRedis("redis://" + silentServer(t) + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cache.SetBreakerClock(c, frozenClock())
	ctx := context.Background()
	openBreaker(t, c)
	start := time.Now()
	if err := c.Ping(ctx); err == nil || errors.Is(err, cache.ErrSkipped) {
		t.Errorf("Ping while open: %v; want a real failure", err)
	}
	if took := time.Since(start); took < 150*time.Millisecond {
		t.Errorf("Ping took %s; want it to have asked Redis", took)
	}
}

// A call past the breaker (BypassBreaker) keeps its usual limit: with the
// breaker open and Redis stuck, it tries Redis, not skipped, and gives up
// after its 200 ms, like any call; it leaves the breaker open.
func TestBypassKeepsItsTimeLimit(t *testing.T) {
	c, err := cache.NewRedis("redis://" + silentServer(t) + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cache.SetBreakerClock(c, frozenClock())
	ctx := cache.BypassBreaker(context.Background())
	openBreaker(t, c)
	for name, call := range map[string]func() error{
		"Set":    func() error { return c.Set(ctx, "k", []byte("v"), time.Minute) },
		"Delete": func() error { return c.Delete(ctx, "k") },
	} {
		start := time.Now()
		err := call()
		if took := time.Since(start); took < 150*time.Millisecond || took > time.Second {
			t.Errorf("%s past the breaker took %s; want about its 200 ms", name, took)
		}
		if err == nil || errors.Is(err, cache.ErrSkipped) {
			t.Errorf("%s past the breaker: %v; want a real failure", name, err)
		}
	}
	if !cache.BreakerOpen(c) {
		t.Error("the bypassing calls closed the breaker")
	}
}

// Many requests at once during an outage (under -race): after the first
// failures, the rest are skipped without waiting.
func TestBreakerConcurrentCalls(t *testing.T) {
	c, err := cache.NewRedis("redis://" + silentServer(t) + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cache.SetBreakerClock(c, frozenClock())
	ctx := context.Background()
	openBreaker(t, c)

	start := time.Now()
	var wg sync.WaitGroup
	var mu sync.Mutex
	notSkipped := 0
	for range 500 {
		wg.Go(func() {
			if err := c.Set(ctx, "k", []byte("v"), time.Minute); !errors.Is(err, cache.ErrSkipped) {
				mu.Lock()
				notSkipped++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if notSkipped != 0 {
		t.Errorf("%d of 500 calls not skipped while open", notSkipped)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("500 skipped calls took %s; want no waiting", took)
	}
}

// openBreaker opens c's breaker with three calls to its stuck Redis. Each
// takes its 200 ms, so c's breaker clock must stand still (frozenClock):
// on a machine running the whole suite, three could take more than the
// breaker's 1 s window (the flaky tests' round, 2026-12-29).
func openBreaker(t *testing.T, c *cache.Redis) {
	t.Helper()
	for range 3 {
		if _, _, err := c.Get(context.Background(), "k"); err == nil || errors.Is(err, cache.ErrSkipped) {
			t.Fatalf("Get on a stuck Redis: %v; want a real failure", err)
		}
	}
	if !cache.BreakerOpen(c) {
		t.Fatal("three timeouts didn't open the breaker")
	}
}
