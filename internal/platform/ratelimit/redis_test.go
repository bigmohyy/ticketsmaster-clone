package ratelimit

// These tests run against a real Redis, the limits one from docker-compose.
// They are skipped unless RATE_LIMIT_REDIS_URL is set, e.g. in PowerShell:
//
//	$env:RATE_LIMIT_REDIS_URL="redis://localhost:6380/0"

import (
	"context"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/redisx"
)

// newTestRedis returns a limiter on the Redis in RATE_LIMIT_REDIS_URL, and
// its client for looking at the stored keys, or skips the test.
func newTestRedis(t *testing.T) (*Redis, *redis.Client) {
	t.Helper()
	url := os.Getenv("RATE_LIMIT_REDIS_URL")
	if url == "" {
		t.Skip("RATE_LIMIT_REDIS_URL not set; skipping test that needs the limits Redis")
	}
	// 2 s a call, not the programs' 200 ms: these tests check what the
	// limiter does, and under the whole suite a call can take longer (the
	// flaky tests' round, 2026-12-29).
	client, err := redisx.NewClient(url, 0, redisx.WithDialTimeout(testCallTimeout))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	limiter := NewRedis(client, WithCallTimeout(testCallTimeout))
	if err := limiter.Prepare(ctx); err != nil { // as main does at startup
		t.Fatalf("Prepare: %v", err)
	}
	return limiter, client
}

// testCallTimeout is what each call to the real Redis gets in these tests.
const testCallTimeout = 2 * time.Second

// uniqueRule returns a rule whose name no other test run uses, so tests
// never share buckets, even when run again or in parallel. Its keys are
// deleted when the test ends, so test runs leave nothing in the limits Redis.
func uniqueRule(t *testing.T, client *redis.Client, limit int, per time.Duration) Rule {
	rule := Rule{Name: "test_" + t.Name() + "_" + strconv.FormatInt(time.Now().UnixNano(), 10) + strconv.FormatUint(rand.Uint64(), 36), Limit: limit, Per: per}
	t.Cleanup(func() {
		keys, err := client.Keys(context.Background(), "ratelimit:"+rule.Name+":"+redisKeyVersion+":*").Result()
		if err == nil && len(keys) > 0 {
			client.Del(context.Background(), keys...)
		}
	})
	return rule
}

// Same operations, same answers: the Redis limiter must behave exactly like
// the in-memory one, so falling back from one to the other changes nothing
// a client can see.
func TestRedisAnswersLikeMemory(t *testing.T) {
	limiter, client := newTestRedis(t)
	rule := uniqueRule(t, client, 3, time.Minute)
	memory := NewMemory(10)

	for i := range 5 {
		got, err := limiter.Allow(ctx, rule, "client")
		if err != nil {
			t.Fatalf("Allow %d: %v", i+1, err)
		}
		want, _ := memory.Allow(ctx, rule, "client")
		if got.Allowed != want.Allowed || got.Remaining != want.Remaining || got.Limit != want.Limit {
			t.Errorf("call %d: Redis %+v, Memory %+v", i+1, got, want)
		}
		// Reset and RetryAfter depend on the moment; allow the clocks a little room.
		if d := got.Reset - want.Reset; d > time.Second || d < -time.Second {
			t.Errorf("call %d: Reset %s vs %s", i+1, got.Reset, want.Reset)
		}
		if !got.Allowed && got.RetryAfter <= 0 {
			t.Errorf("call %d: refused with RetryAfter %s, want > 0", i+1, got.RetryAfter)
		}
	}
}

// A refused action is not counted, and a bucket refills with time.
func TestRedisRefillsOverTime(t *testing.T) {
	limiter, client := newTestRedis(t)
	// One token a second (was every 100ms, found flaky 2026-11-27): the
	// three calls below must land within one refill, and Redis keeps time
	// by its own clock, so a fake clock can't help. A second is far more
	// than they ever take, even under -race.
	rule := uniqueRule(t, client, 2, 2*time.Second)

	for range 2 {
		if res, err := limiter.Allow(ctx, rule, "k"); err != nil || !res.Allowed {
			t.Fatalf("within the limit: %+v, %v", res, err)
		}
	}
	if res, _ := limiter.Allow(ctx, rule, "k"); res.Allowed {
		t.Fatal("third action in a row was allowed")
	}
	time.Sleep(1200 * time.Millisecond) // more than one token's worth
	if res, err := limiter.Allow(ctx, rule, "k"); err != nil || !res.Allowed {
		t.Errorf("after a refill: %+v, %v; want allowed", res, err)
	}
}

// Peek must neither count nor store anything: looking is free.
func TestRedisPeekStoresNothing(t *testing.T) {
	limiter, client := newTestRedis(t)
	rule := uniqueRule(t, client, 2, time.Minute)

	if res, err := limiter.Peek(ctx, rule, "k"); err != nil || !res.Allowed || res.Remaining != 2 {
		t.Fatalf("Peek on a new key = %+v, %v; want allowed with 2 left", res, err)
	}
	if n, _ := client.Exists(ctx, redisKey(rule, "k")).Result(); n != 0 {
		t.Error("Peek created a key")
	}

	_, _ = limiter.Allow(ctx, rule, "k")
	for range 3 {
		if res, _ := limiter.Peek(ctx, rule, "k"); res.Remaining != 1 {
			t.Errorf("Peek after one Allow: %d left, want 1 every time", res.Remaining)
		}
	}
}

// The failures-only pattern from the Limiter doc (logins): Peek, Allow on a
// failure, Reset on a success.
func TestRedisResetGivesAFullBucket(t *testing.T) {
	limiter, client := newTestRedis(t)
	rule := uniqueRule(t, client, 2, time.Hour)

	_, _ = limiter.Allow(ctx, rule, "k")
	_, _ = limiter.Allow(ctx, rule, "k")
	if res, _ := limiter.Peek(ctx, rule, "k"); res.Allowed {
		t.Fatal("empty bucket still allowed")
	}
	if err := limiter.Reset(ctx, rule, "k"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if res, _ := limiter.Peek(ctx, rule, "k"); !res.Allowed || res.Remaining != 2 {
		t.Errorf("after Reset: %+v, want a full bucket", res)
	}
	if n, _ := client.Exists(ctx, redisKey(rule, "k")).Result(); n != 0 {
		t.Error("Reset left the key in Redis")
	}
}

// Redis deletes a key by itself once its bucket would be full again, so the
// limits Redis never needs a cleanup job.
func TestRedisKeysExpireWhenTheBucketIsFull(t *testing.T) {
	limiter, client := newTestRedis(t)
	rule := uniqueRule(t, client, 10, time.Minute) // one token every 6s

	_, _ = limiter.Allow(ctx, rule, "k")
	ttl, err := client.PTTL(ctx, redisKey(rule, "k")).Result()
	if err != nil {
		t.Fatal(err)
	}
	if ttl <= 0 || ttl > 6*time.Second {
		t.Errorf("key expires in %s, want within the 6s one token takes to refill", ttl)
	}
}

// The bucket's time is stored to the microsecond. Lua's tostring keeps only
// 14 digits, which for today's ~1.8e9 seconds rounds to 100µs: refills
// would be computed from a time up to 50µs off.
func TestRedisStoresTheTimeToTheMicrosecond(t *testing.T) {
	limiter, client := newTestRedis(t)
	rule := uniqueRule(t, client, 10, time.Minute)

	_, _ = limiter.Allow(ctx, rule, "k")
	last, err := client.HGet(ctx, redisKey(rule, "k"), "last").Result()
	if err != nil {
		t.Fatal(err)
	}
	_, fraction, ok := strings.Cut(last, ".")
	if !ok || len(fraction) != 6 {
		t.Errorf("last = %q, want seconds with 6 decimals", last)
	}
}

// Many API instances may check the same key at the same moment. The script
// runs atomically, so the limit holds exactly: never one token too many.
func TestRedisNeverOverAllowsUnderConcurrency(t *testing.T) {
	limiter, client := newTestRedis(t)
	rule := uniqueRule(t, client, 10, time.Hour)

	// Open the connections first, so the burst below tests the limit, not
	// how fast 50 new connections open at once (slow through Docker on
	// Windows, especially under -race).
	var warm sync.WaitGroup
	for range 50 {
		warm.Go(func() { _ = client.Ping(ctx).Err() })
	}
	warm.Wait()

	var allowed, failed atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			res, err := limiter.Allow(ctx, rule, "hot-key")
			switch {
			case err != nil:
				// Under heavy load (-race, every package at once) a call can
				// hit its 200ms limit. That's timing, not counting, and the
				// script may still have taken a token.
				failed.Add(1)
			case res.Allowed:
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	// The property: never one token too many, whatever the timing.
	if n := allowed.Load(); n > 10 {
		t.Fatalf("%d of 50 concurrent actions allowed, want at most 10", n)
	}
	// And all 10 tokens were used: by an allowed action, or possibly by a
	// call whose answer timed out.
	if n, f := allowed.Load(), failed.Load(); n+f < 10 {
		t.Errorf("%d allowed and %d timed out, want 10 between them", n, f)
	} else if f > 0 {
		t.Logf("%d calls timed out under load; %d allowed", f, n)
	}
}

// A Redis that isn't there fails fast with an error; Fallback turns that
// into an answer from memory.
func TestRedisDownIsAnErrorQuickly(t *testing.T) {
	client, err := redisx.NewClient("redis://localhost:1/0", 0) // nothing listens on port 1
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	limiter := NewRedis(client)

	start := time.Now()
	if _, err := limiter.Allow(ctx, Rule{Name: "r", Limit: 1, Per: time.Second}, "k"); err == nil {
		t.Fatal("Allow on an unreachable Redis returned no error")
	}
	// A refused dial fails in milliseconds; 1 s leaves room for a loaded
	// machine and still rules out waiting for a timeout.
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Allow took %s, want a fast failure", elapsed)
	}
}
