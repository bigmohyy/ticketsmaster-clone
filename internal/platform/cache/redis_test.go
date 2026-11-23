package cache_test

import (
	"context"
	"io"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
)

func TestNewRedisRejectsABadURL(t *testing.T) {
	if _, err := cache.NewRedis("not-a-redis-url"); err == nil {
		t.Error("NewRedis accepted an invalid URL")
	}
}

func TestNewRedisDoesNotConnect(t *testing.T) {
	// Nothing listens on port 1. NewRedis must still succeed: the API starts
	// even when Redis is down.
	c, err := cache.NewRedis("redis://localhost:1/0")
	if err != nil {
		t.Fatalf("NewRedis: %v", err)
	}
	defer c.Close()

	// And every call fails fast: within about one 200ms deadline, never
	// after go-redis's default dial retries (5 attempts, seconds in total).
	ctx := context.Background()
	calls := map[string]func() error{
		"Get":     func() error { _, _, err := c.Get(ctx, "k"); return err },
		"Set":     func() error { return c.Set(ctx, "k", []byte("v"), time.Minute) },
		"SetMany": func() error { return c.SetMany(ctx, map[string][]byte{"a": {1}, "b": {2}}, time.Minute) },
		"Ping":    func() error { return c.Ping(ctx) },
	}
	for name, call := range calls {
		start := time.Now()
		if err := call(); err == nil {
			t.Errorf("%s on an unreachable Redis returned no error", name)
		}
		if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
			t.Errorf("%s took %s, want a failure within about 200ms", name, elapsed)
		}
	}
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
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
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
	c, err := cache.NewRedis(url)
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
	key := "test:cache:" + strconv.FormatInt(time.Now().UnixNano(), 10)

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
	prefix := "test:cache:many:" + strconv.FormatInt(time.Now().UnixNano(), 10) + ":"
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
// deadline to its network reads; otherwise both would wait the same.
func TestStuckRedisCallsStopAtTheirOwnDeadline(t *testing.T) {
	c, err := cache.NewRedis("redis://" + silentServer(t) + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()

	start := time.Now()
	if _, _, err := c.Get(ctx, "k"); err == nil {
		t.Fatal("Get on a stuck Redis returned no error")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("Get took %s, want about 200ms", elapsed)
	}

	start = time.Now()
	if err := c.SetMany(ctx, map[string][]byte{"a": {1}}, time.Minute); err == nil {
		t.Fatal("SetMany on a stuck Redis returned no error")
	}
	if elapsed := time.Since(start); elapsed < time.Second || elapsed > 3*time.Second {
		t.Errorf("SetMany took %s, want about 2s (its longer limit)", elapsed)
	}
}

func TestRedisTTL(t *testing.T) {
	c := newTestRedis(t)
	ctx := context.Background()
	key := "test:cache:ttl:" + strconv.FormatInt(time.Now().UnixNano(), 10)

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
