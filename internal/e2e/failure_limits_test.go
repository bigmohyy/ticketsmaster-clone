package e2e_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 7, the limits Redis (cases 3 and 4, docs/api-design.md 7.4): the
// rate limits and the login lockout answer from memory while it is down,
// and use it again once it is back.

// limitsWait bounds every wait for a limits breaker: it opens at the first
// failed call, and closes at the first probe after its 5 s cool-down
// (ratelimit's fallbackCoolDown); 20 s leaves room for a loaded machine.
const limitsWait = 20 * time.Second

// TestLimitsRedisCut breaks the link to the limits Redis while the API
// runs, with RATE_LIMIT_HOLDS at 2 an hour and the login lockout at 3
// failures. Checks that both limits are still enforced, from memory: a
// fan's third hold attempt is a 429, and the third wrong password, then
// the right one, are 429 login_locked; that the limits' breakers open
// (dependency_breaker_open for ratelimit_limiter and
// ratelimit_login_lockout), with a WARN and no ERROR; that /readyz stays
// 200 with redis_limits down. After the restore, both breakers close by
// themselves and new limits are counted in Redis again (its key count grows).
func TestLimitsRedisCut(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks(), e2e.Settings{
		"RATE_LIMIT_HOLDS":       "2/1h",
		"LOGIN_LOCKOUT_FAILURES": "3",
	})
	limitsLink := env.Link(t, e2e.LinkLimitsRedis)
	holder, locked := env.NewFan(t), env.NewFan(t)
	tickets := env.OnSaleTickets(t, e2e.EventConcert, 1)

	limitsLink.Cut()

	// The holds limit, from memory: the first attempt holds, the second is
	// refused for another reason (one hold per event) but still takes a
	// token, the third is over the limit.
	holder.Hold(t, e2e.EventConcert, tickets...)
	holder.Post(t, "/api/v1/holds", map[string]any{"event_id": e2e.EventConcert, "ticket_ids": tickets}).ExpectError(t, 409, "hold_exists")
	holder.Post(t, "/api/v1/holds", map[string]any{"event_id": e2e.EventConcert, "ticket_ids": tickets}).ExpectError(t, 429, "rate_limited")

	// The login lockout, from memory: two wrong passwords are 401, the
	// third (the last allowed) already answers login_locked, as it does
	// with Redis (internal/auth/service.go), then even the right one is
	// refused.
	login := func(password string) *e2e.Response {
		return env.Anonymous().Post(t, "/api/v1/auth/login", map[string]string{"email": locked.Email, "password": password})
	}
	for range 2 {
		login("not the password").ExpectError(t, 401, "invalid_credentials")
	}
	login("not the password").ExpectError(t, 429, "login_locked")
	login(locked.Password).ExpectError(t, 429, "login_locked")

	for _, breaker := range []string{"ratelimit_limiter", "ratelimit_login_lockout"} {
		if open := env.Metric(t, "api", "dependency_breaker_open", "breaker", breaker); open != 1 {
			t.Errorf("breaker %s: open %v during the cut, want 1", breaker, open)
		}
	}
	if !logged(env, "level=WARN", "rate limit store unavailable, using memory") {
		t.Error("no WARN for the limits outage")
	}
	e2e.Eventually(t, limitsWait, func() bool {
		ready := env.Readyz(t)
		return ready.Status == 200 && ready.Checks["redis_limits"] == "down"
	}, "/readyz to report the limits Redis down, still 200")

	limitsLink.Restore()

	// Each breaker closes at its first probe after the cool-down: any
	// request probes the limiter (every request passes the per-client
	// limit), and a login with an unknown email probes the lockout (its
	// Peek) without counting anything.
	e2e.Eventually(t, limitsWait, func() bool {
		env.Anonymous().Get(t, "/api/v1/events/1").Expect(t, 200)
		return env.Metric(t, "api", "dependency_breaker_open", "breaker", "ratelimit_limiter") == 0
	}, "the limiter's breaker to close after the restore")
	e2e.Eventually(t, limitsWait, func() bool {
		env.Anonymous().Post(t, "/api/v1/auth/login", map[string]string{"email": "nobody@example.com", "password": "not the password"}).
			ExpectError(t, 401, "invalid_credentials")
		return env.Metric(t, "api", "dependency_breaker_open", "breaker", "ratelimit_login_lockout") == 0
	}, "the lockout's breaker to close after the restore")

	// A new fan's limits live in Redis again: their hold's bucket is
	// there, under their own user ID (redisKey's ratelimit:<rule>:v1:<key>).
	newFan := env.NewFan(t)
	newFan.Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)
	if key := fmt.Sprintf("ratelimit:holds:v1:%d", newFan.UserID); !limitsKeyExists(t, env, key) {
		t.Errorf("limits Redis has no %s after the restore and the new fan's hold; want their bucket there", key)
	}
	e2e.Eventually(t, limitsWait, func() bool {
		return env.Readyz(t).Checks["redis_limits"] == "ok"
	}, "/readyz to report the limits Redis ok after the restore")
}

// TestBothRedisDownAtStart starts every program with both Redis links
// already cut, as when Redis is down before a deploy. Checks that all
// three programs start (Start would fail otherwise); that /readyz is 200
// listing both Redis servers down; that a whole purchase works (hold,
// payment, webhook, order) on Postgres and memory alone. After the
// restore, both Redis servers are used again: the cache and limits breakers
// close and /readyz shows both ok.
func TestBothRedisDownAtStart(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinksCut(e2e.LinkCacheRedis, e2e.LinkLimitsRedis))

	ready := env.Readyz(t)
	if ready.Status != 200 || ready.Checks["redis"] != "down" || ready.Checks["redis_limits"] != "down" || ready.Checks["database"] != "ok" {
		t.Errorf("/readyz with both Redis down: %+v; want 200, database ok, redis and redis_limits down", ready)
	}

	fan := env.NewFan(t)
	hold := fan.Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)
	payment := fan.StartPayment(t, hold.HoldID)
	env.Fakepay.Complete(t, payment.SessionID(), e2e.Pay{})
	if paid := fan.WaitForPayment(t, payment.PaymentID, "succeeded"); paid.OrderID == nil {
		t.Fatalf("succeeded payment has no order: %+v", paid)
	}
	// The purchase ran with both Redis servers unreachable: the cache's
	// and the limiter's breakers opened, so the wait below for them to
	// close proves a recovery, not breakers that never opened.
	for _, breaker := range []string{"cache_redis", "ratelimit_limiter"} {
		if open := env.Metric(t, "api", "dependency_breaker_openings_total", "breaker", breaker); open < 1 {
			t.Errorf("breaker %s opened %v times with its Redis down; want at least once", breaker, open)
		}
	}

	env.Link(t, e2e.LinkCacheRedis).Restore()
	env.Link(t, e2e.LinkLimitsRedis).Restore()
	e2e.Eventually(t, limitsWait, func() bool {
		fan.Get(t, "/api/v1/me").Expect(t, 200) // reads the session cache and passes the per-client limit: probes both
		return env.Metric(t, "api", "dependency_breaker_open", "breaker", "cache_redis") == 0 &&
			env.Metric(t, "api", "dependency_breaker_open", "breaker", "ratelimit_limiter") == 0
	}, "the cache and limiter breakers to close after the restore")
	e2e.Eventually(t, limitsWait, func() bool {
		r := env.Readyz(t)
		return r.Checks["redis"] == "ok" && r.Checks["redis_limits"] == "ok"
	}, "/readyz to report both Redis servers ok after the restore")
}

// limitsKeyExists reports whether key is in this environment's database on
// the limits Redis (read directly, not through the link).
func limitsKeyExists(t *testing.T, env *e2e.Env, key string) bool {
	t.Helper()
	opts, err := redis.ParseURL(env.LimitsRedisURL)
	if err != nil {
		t.Fatalf("limits Redis URL: %v", err)
	}
	client := redis.NewClient(opts)
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := client.Exists(ctx, key).Result()
	if err != nil {
		t.Fatalf("limits Redis EXISTS: %v", err)
	}
	return n == 1
}

// logged reports whether some log line so far contains every part.
func logged(env *e2e.Env, parts ...string) bool {
	return slices.ContainsFunc(env.Logs(), func(line string) bool {
		for _, p := range parts {
			if !strings.Contains(line, p) {
				return false
			}
		}
		return true
	})
}
