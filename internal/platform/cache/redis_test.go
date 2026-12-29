package cache_test

import (
	"context"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

func TestNewRedisRejectsABadURL(t *testing.T) {
	if _, err := cache.NewRedis("not-a-redis-url"); err == nil {
		t.Error("NewRedis accepted an invalid URL")
	}
}

func TestNewRedisDoesNotConnect(t *testing.T) {
	// Nothing listens on port 1. NewRedis must still succeed: the API starts
	// even when Redis is down. Each call gets a client of its own, so no
	// breaker opened by the others skips it.
	newClient := func() (*cache.Redis, *countingDials) {
		c, err := cache.NewRedis("redis://localhost:1/0")
		if err != nil {
			t.Fatalf("NewRedis: %v", err)
		}
		t.Cleanup(func() { c.Close() })
		dials := &countingDials{}
		c.AddHook(dials)
		return c, dials
	}

	// And every call fails fast: one dial attempt, never go-redis's default
	// dial retries (5 attempts, seconds in total). Counted, and timed only
	// loosely: a 300 ms bound failed on a machine running the whole suite
	// (the flaky tests' round, 2026-12-29).
	ctx := context.Background()
	calls := map[string]func(c *cache.Redis) error{
		"Get":     func(c *cache.Redis) error { _, _, err := c.Get(ctx, "k"); return err },
		"Set":     func(c *cache.Redis) error { return c.Set(ctx, "k", []byte("v"), time.Minute) },
		"SetMany": func(c *cache.Redis) error { return c.SetMany(ctx, map[string][]byte{"a": {1}, "b": {2}}, time.Minute) },
		"Ping":    func(c *cache.Redis) error { return c.Ping(ctx) },
	}
	for name, call := range calls {
		c, dials := newClient()
		start := time.Now()
		if err := call(c); err == nil {
			t.Errorf("%s on an unreachable Redis returned no error", name)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("%s took %s, want a failure within about 200ms", name, elapsed)
		}
		// A pipeline (SetMany) dials once on go-redis's full-duplex path,
		// then once on its pooled path: two attempts, not retries.
		want := int64(1)
		if name == "SetMany" {
			want = 2
		}
		if n := dials.n.Load(); n != want {
			t.Errorf("%s dialed %d times, want %d (no retries)", name, n, want)
		}
	}
}

// countingDials counts a client's attempts to open a connection.
type countingDials struct{ n atomic.Int64 }

func (h *countingDials) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		h.n.Add(1)
		return next(ctx, network, addr)
	}
}

func (h *countingDials) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }

func (h *countingDials) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// 10.255.255.1 is a private address that normally doesn't answer at all,
// so a connection attempt hangs until its timeout instead of being refused
// at once: the slow kind of outage.
func TestUnansweredRedisFailsWithinTheDeadline(t *testing.T) {
	c, err := cache.NewRedis("redis://10.255.255.1:6379/0")
	if err != nil {
		t.Fatalf("NewRedis: %v", err)
	}
	defer c.Close()

	start := time.Now()
	if _, _, err := c.Get(context.Background(), "k"); err == nil {
		t.Skip("something answered at 10.255.255.1 on this network")
	}
	// Loosely: go-redis's own dial timeout would be 5 s (a 300 ms bound
	// failed on a machine running the whole suite, the flaky tests' round).
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Get took %s, want a failure within about 200ms", elapsed)
	}
}

// newTestRedis connects to the Redis in REDIS_URL, or skips the test.
//
// The first connection is opened with a longer deadline (cache.WarmUp, see
// export_test.go): with the 200ms of a real call, it failed now and then
// when the whole suite ran at once ("Ping: i/o timeout").
func newTestRedis(t *testing.T) *cache.Redis {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set")
	}
	// 2 s a call, not the programs' 200 ms: these tests check what Redis
	// does, and under the whole suite a call can take longer (the flaky
	// tests' round, 2026-12-29). The deadline tests build their own client.
	c, err := cache.NewRedis(url, cache.WithCallTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("NewRedis: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	if err := cache.WarmUp(context.Background(), c); err != nil {
		t.Fatalf("warm up: %v", err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	return c
}

func TestRedisSetGetAndExpiry(t *testing.T) {
	c := newTestRedis(t)
	ctx := context.Background()
	// A unique key, so parallel or repeated runs never see each other's data.
	key := "test:cache:" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36)

	if _, found, err := c.Get(ctx, key); err != nil || found {
		t.Fatalf("Get before Set: found=%v err=%v, want a miss", found, err)
	}

	if err := c.Set(ctx, key, []byte("hello"), 100*time.Millisecond); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, found, err := c.Get(ctx, key)
	if err != nil || !found || string(got) != "hello" {
		t.Fatalf("Get after Set = %q, found=%v, err=%v; want \"hello\"", got, found, err)
	}

	time.Sleep(200 * time.Millisecond)
	if _, found, err := c.Get(ctx, key); err != nil || found {
		t.Errorf("Get after the TTL: found=%v err=%v, want a miss", found, err)
	}
}

func TestRedisSetManyStoresEveryKey(t *testing.T) {
	c := newTestRedis(t)
	ctx := context.Background()
	prefix := "test:cache:many:" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36) + ":"
	values := map[string][]byte{prefix + "a": []byte("1"), prefix + "b": []byte("2"), prefix + "c": []byte("3")}

	if err := c.SetMany(ctx, values, time.Minute); err != nil {
		t.Fatalf("SetMany: %v", err)
	}
	for key, want := range values {
		got, found, err := c.Get(ctx, key)
		if err != nil || !found || string(got) != string(want) {
			t.Errorf("Get(%s) = %q, found=%v, err=%v; want %q", key, got, found, err, want)
		}
	}
	if err := c.SetMany(ctx, nil, time.Minute); err != nil {
		t.Errorf("SetMany with nothing to store: %v", err)
	}
}

// silentServer accepts connections and reads from them, but never answers:
// a Redis that is up but stuck. It returns its "host:port".
func silentServer(t *testing.T) string {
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
				return // listener closed
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return ln.Addr().String()
}

// A request's call gives up after opTimeout (200ms), the worker's SetMany
// after bulkTimeout (2s). This only holds if go-redis applies each call's
// deadline to its network reads; otherwise both would wait the same. Each
// call gets its own client: the first failure opens a client's breaker,
// which would skip the second call.
func TestStuckRedisCallsStopAtTheirOwnDeadline(t *testing.T) {
	addr := silentServer(t)
	newClient := func() *cache.Redis {
		c, err := cache.NewRedis("redis://" + addr + "/0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	ctx := context.Background()
	c := newClient()

	start := time.Now()
	if _, _, err := c.Get(ctx, "k"); err == nil {
		t.Fatal("Get on a stuck Redis returned no error")
	}
	// About 200 ms; 1 s leaves room for a loaded machine and still rules
	// out a call without the deadline (it would wait forever).
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Get took %s, want about 200ms", elapsed)
	}

	start = time.Now()
	if err := newClient().SetMany(ctx, map[string][]byte{"a": {1}}, time.Minute); err == nil {
		t.Fatal("SetMany on a stuck Redis returned no error")
	}
	if elapsed := time.Since(start); elapsed < time.Second || elapsed > 3*time.Second {
		t.Errorf("SetMany took %s, want about 2s (its longer limit)", elapsed)
	}
}

// WithCallTimeout (the tests' longer budget) is each call's limit: a Get
// on a stuck Redis waits about it, not 200 ms.
func TestWithCallTimeout(t *testing.T) {
	c, err := cache.NewRedis("redis://"+silentServer(t)+"/0", cache.WithCallTimeout(600*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	start := time.Now()
	if _, _, err := c.Get(context.Background(), "k"); err == nil {
		t.Fatal("Get on a stuck Redis returned no error")
	}
	if elapsed := time.Since(start); elapsed < 500*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("Get took %s, want about its 600 ms", elapsed)
	}
}

func TestRedisTTL(t *testing.T) {
	c := newTestRedis(t)
	ctx := context.Background()
	key := "test:cache:ttl:" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36)
	t.Cleanup(func() { _ = c.Delete(context.Background(), key) })

	if _, found, err := c.TTL(ctx, key); err != nil || found {
		t.Fatalf("TTL of a missing key: found=%v err=%v, want not found", found, err)
	}
	if err := c.Set(ctx, key, []byte("v"), time.Hour); err != nil {
		t.Fatal(err)
	}
	left, found, err := c.TTL(ctx, key)
	if err != nil || !found || left <= 59*time.Minute || left > time.Hour {
		t.Errorf("TTL = %s, found=%v, err=%v; want about 1h", left, found, err)
	}
}

func TestRedisDelete(t *testing.T) {
	c := newTestRedis(t)
	ctx := context.Background()
	prefix := "test:cache:delete:" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36) + ":"
	a, b, missing := prefix+"a", prefix+"b", prefix+"never-set"
	for _, key := range []string{a, b} {
		if err := c.Set(ctx, key, []byte("v"), time.Minute); err != nil {
			t.Fatal(err)
		}
	}

	// Several keys at once, including one that doesn't exist: not an error.
	if err := c.Delete(ctx, a, b, missing); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	for _, key := range []string{a, b} {
		if _, found, err := c.Get(ctx, key); err != nil || found {
			t.Errorf("%s after Delete: found=%v err=%v, want gone", key, found, err)
		}
	}
	if err := c.Delete(ctx); err != nil {
		t.Errorf("Delete with no keys: %v", err)
	}
}

// No error may repeat a key: a session's key holds its token hash, and
// callers log these errors (on every request, while Redis is down).
func TestRedisErrorsNameNoKey(t *testing.T) {
	c, err := cache.NewRedis("redis://localhost:1/0") // nothing listens on port 1
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	const key = "auth:session:v1:secret-looking-hash"
	calls := map[string]func() error{
		"Get":     func() error { _, _, err := c.Get(ctx, key); return err },
		"Set":     func() error { return c.Set(ctx, key, []byte("v"), time.Minute) },
		"SetMany": func() error { return c.SetMany(ctx, map[string][]byte{key: []byte("v")}, time.Minute) },
		"SetNX":   func() error { _, err := c.SetNX(ctx, key, []byte("v"), time.Minute); return err },
		"Delete":  func() error { return c.Delete(ctx, key) },
		"TTL":     func() error { _, _, err := c.TTL(ctx, key); return err },
		"CountDistinct": func() error {
			_, _, _, err := c.CountDistinct(ctx, key, "1", time.Minute, key+":flag")
			return err
		},
	}
	for name, call := range calls {
		err := call()
		if err == nil {
			t.Errorf("%s on an unreachable Redis returned no error", name)
			continue
		}
		if strings.Contains(err.Error(), "secret-looking-hash") {
			t.Errorf("%s: the error contains the key: %v", name, err)
		}
	}
}

// CountDistinct counts each member once, gives a new key its expiry once
// (a later add doesn't push it back), and reports the flag key's time
// left: none while missing, about its TTL once set.
func TestRedisCountDistinct(t *testing.T) {
	c := newTestRedis(t)
	ctx := context.Background()
	key := "test:cache:distinct:" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36)
	flag := key + ":flag"
	t.Cleanup(func() { _ = c.Delete(context.Background(), key, flag) })

	if n, _, found, err := c.CountDistinct(ctx, key, "1", time.Minute, flag); err != nil || n != 1 || found {
		t.Fatalf("first add = %d, %v, %v; want 1, no flag", n, found, err)
	}
	first, _, err := c.TTL(ctx, key)
	if err != nil || first <= 0 || first > time.Minute {
		t.Fatalf("TTL after the first add = %s, %v; want up to a minute", first, err)
	}
	time.Sleep(1100 * time.Millisecond) // TTL has whole seconds
	if n, _, _, err := c.CountDistinct(ctx, key, "1", time.Minute, flag); err != nil || n != 1 {
		t.Errorf("the same member again = %d, %v; want still 1", n, err)
	}
	if err := c.Set(ctx, flag, []byte("1"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if n, left, found, err := c.CountDistinct(ctx, key, "2", time.Minute, flag); err != nil || n != 2 || !found || left <= 59*time.Second || left > time.Minute {
		t.Fatalf("a second member = %d, %s, %v, %v; want 2, the flag with about a minute left", n, left, found, err)
	}
	if left, _, err := c.TTL(ctx, key); err != nil || left >= first {
		t.Errorf("TTL after later adds = %s (first %s), %v; want it not pushed back", left, first, err)
	}
}

// SetNX writes only into an empty key, and never overwrites.
func TestRedisSetNX(t *testing.T) {
	c := newTestRedis(t)
	ctx := context.Background()
	key := "test:cache:setnx:" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36)
	t.Cleanup(func() { _ = c.Delete(context.Background(), key) })

	if stored, err := c.SetNX(ctx, key, []byte("first"), time.Minute); err != nil || !stored {
		t.Fatalf("SetNX on an empty key = %v, %v; want stored", stored, err)
	}
	if stored, err := c.SetNX(ctx, key, []byte("second"), time.Minute); err != nil || stored {
		t.Errorf("SetNX on a taken key = %v, %v; want not stored, no error", stored, err)
	}
	if v, _, _ := c.Get(ctx, key); string(v) != "first" {
		t.Errorf("value = %q, want the first one kept", v)
	}
	if left, found, _ := c.TTL(ctx, key); !found || left <= 0 || left > time.Minute {
		t.Errorf("TTL = %s, found %v; want at most a minute", left, found)
	}
}
