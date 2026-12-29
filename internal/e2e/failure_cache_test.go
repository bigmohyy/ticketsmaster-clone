package e2e_test // the black-box test package: only e2e's exported helpers, as a fan's app would see the system

import ( // the standard library first, then our packages
	"slices"  // slices.ContainsFunc, to search the log lines
	"strings" // strings.Contains, to match one log line
	"testing" // every Go test takes a *testing.T
	"time"    // durations for Eventually's timeouts

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e" // the harness: Start, the links, the clients, the metrics
)

// Group 7: failure modes. Each test breaks one dependency through a link
// (or stops a program), checks the system degrades the way the design
// says, restores it, and checks it recovers on its own.

// breakerWait bounds every wait for the cache breaker: it opens within a
// request or two of the cut, and closes at the first probe after its 5 s
// cool-down; 20 s leaves room for a loaded CI machine.
const breakerWait = 20 * time.Second // a named constant: the reason for the number is written once

// TestCacheRedisCut (case 1): the cache Redis goes away mid-run while a
// fan is logged in. Checks that the fan's requests keep working from
// Postgres, the cache breaker opens once (gauge, openings, skipped calls),
// the outage is logged at WARN and never ERROR, /readyz stays 200 with the
// cache reported down, and after the restore the breaker closes by itself
// and /readyz shows the cache ok again.
func TestCacheRedisCut(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())         // the three programs, each dependency behind a proxy the test controls
	cacheLink := env.Link(t, e2e.LinkCacheRedis) // the proxy between the API and the cache Redis (skips without REDIS_URL)
	fan := env.NewFan(t)                         // a signed-up, logged-in fan: every request of theirs reads the session cache

	fan.Get(t, "/api/v1/me").Expect(t, 200)                                                         // works before the cut: their session is now cached in Redis
	openings := env.Metric(t, "api", "dependency_breaker_openings_total", "breaker", "cache_redis") // how many times it opened so far (0): compared after the cut

	cacheLink.Cut() // Redis is gone: open connections are closed, new ones closed at once

	// Each request still answers 200 (the session read falls back to
	// Postgres); after a few failed Redis calls the breaker opens.
	e2e.Eventually(t, breakerWait, func() bool { // polls the function until it returns true, or fails the test after breakerWait
		fan.Get(t, "/api/v1/me").Expect(t, 200)                                               // the fan never notices: Postgres answers
		return env.Metric(t, "api", "dependency_breaker_open", "breaker", "cache_redis") == 1 // 1 while the breaker skips calls
	}, "the cache breaker to open after the cut") // the message if it never happens

	if got := env.Metric(t, "api", "dependency_breaker_openings_total", "breaker", "cache_redis"); got != openings+1 { // one outage, one opening
		t.Errorf("breaker openings went from %v to %v; want one more", openings, got) // Errorf: report and go on, the other checks still say something
	}
	fan.Get(t, "/api/v1/me").Expect(t, 200)                                                                                // a request while open: its cache read is skipped, not sent
	if skipped := env.Metric(t, "api", "dependency_breaker_skipped_calls_total", "breaker", "cache_redis"); skipped == 0 { // skipped calls are counted
		t.Error("no call skipped while the breaker is open") // the breaker would then be open but not saving the 200 ms waits
	}
	warned := slices.ContainsFunc(env.Logs(), func(line string) bool { // searches every log line so far
		return strings.Contains(line, "level=WARN") && strings.Contains(line, "cache redis unavailable") // the breaker's opening line
	})
	if !warned {
		t.Error("no WARN for the cache outage") // an outage must be visible in the log; that it's never ERROR, the cleanup checks
	}

	// /readyz answers 200 (the cache is optional) and says it is down.
	// Its answer is reused for a second, so it is polled.
	e2e.Eventually(t, breakerWait, func() bool {
		ready := env.Readyz(t)                                        // GET /readyz: the status and each dependency's state
		return ready.Status == 200 && ready.Checks["redis"] == "down" // "redis" is the cache, "redis_limits" the limits Redis
	}, "/readyz to report the cache down, still 200")

	cacheLink.Restore() // Redis is reachable again; nothing else is done: recovery must be automatic

	// The breaker probes Redis after its 5 s cool-down and closes on the
	// first answer; requests keep coming, as in production.
	e2e.Eventually(t, breakerWait, func() bool {
		fan.Get(t, "/api/v1/me").Expect(t, 200)                                               // traffic: one of these requests is the probe
		return env.Metric(t, "api", "dependency_breaker_open", "breaker", "cache_redis") == 0 // closed: calls reach Redis again
	}, "the cache breaker to close after the restore")
	e2e.Eventually(t, breakerWait, func() bool {
		return env.Readyz(t).Checks["redis"] == "ok" // the health check sees the cache again
	}, "/readyz to report the cache ok after the restore")
} // the cleanup stops the programs and fails the test if any logged an ERROR or didn't stop cleanly
