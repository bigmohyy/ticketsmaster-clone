package cache_test

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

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
	c, err := cache.NewRedis(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var clockMu sync.Mutex
	clock := time.Now()
	cache.SetBreakerClock(c, func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock })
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
	if _, _, err := c.Get(ctx, key); err == nil || errors.Is(err, cache.ErrSkipped) {
		t.Fatalf("first Get after the outage: %v; want a real failure", err)
	}
	t.Logf("the first failure took %s", time.Since(start))
	if !cache.BreakerOpen(c) {
		t.Fatal("the breaker isn't open after a failure")
	}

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
	for name, call := range calls {
		start := time.Now()
		err := call()
		if took := time.Since(start); took > 20*time.Millisecond {
			t.Errorf("%s while open took %s; want no wait", name, took)
		}
		if !errors.Is(err, cache.ErrSkipped) {
			t.Errorf("%s while open: %v; want ErrSkipped", name, err)
		}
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
	if took := time.Since(start); took < 150*time.Millisecond {
		t.Errorf("the probe took %s; want it to have tried Redis (about 200ms)", took)
	}
	if _, _, err := c.Get(ctx, key); !errors.Is(err, cache.ErrSkipped) {
		t.Errorf("after a failed probe: %v; want skipped again", err)
	}

	proxy.start()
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
	if err := c.Delete(ctx, key); err != nil {
		t.Errorf("Delete once closed: %v", err)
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
	c, err := cache.NewRedis("redis://" + silentServer(t) + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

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
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("Get with 10ms left took %s; want its own short deadline", took)
	}
	if cache.BreakerOpen(c) {
		t.Fatal("the caller's own cancellation or short deadline opened the breaker")
	}
	// Yet a full call that times out does open it.
	if _, _, err := c.Get(context.Background(), "k"); err == nil || errors.Is(err, cache.ErrSkipped) {
		t.Fatalf("Get after the cancellations: %v; want it tried (a real timeout)", err)
	}
	if !cache.BreakerOpen(c) {
		t.Error("a full timeout didn't open the breaker")
	}
}

// Ping is a check (/readyz): it asks Redis even while the breaker is open,
// so readiness reports what Redis does now, and it doesn't close it.
func TestPingBypassesTheBreaker(t *testing.T) {
	c, err := cache.NewRedis("redis://" + silentServer(t) + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	_, _, _ = c.Get(ctx, "k") // opens it
	if !cache.BreakerOpen(c) {
		t.Fatal("not open")
	}
	start := time.Now()
	if err := c.Ping(ctx); err == nil || errors.Is(err, cache.ErrSkipped) {
		t.Errorf("Ping while open: %v; want a real failure", err)
	}
	if took := time.Since(start); took < 150*time.Millisecond {
		t.Errorf("Ping took %s; want it to have asked Redis", took)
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
	ctx := context.Background()
	_, _, _ = c.Get(ctx, "k") // opens it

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
