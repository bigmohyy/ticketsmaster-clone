package e2e_test // the black-box test package: only e2e's exported helpers, as a fan's app would see the system

import ( // the standard library first, then our packages
	"fmt"     // fmt.Sprintf, for the match's event page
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
	expectCacheGets(t, env, fan)                                                                    // and the session read is a Redis GET the test can see: the check below can fail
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
	expectNoCacheGets(t, env, fan)                                                                                         // while open, the session reads are skipped, never sent to Redis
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

// TestCacheRedisStalled (case 2) stalls the link to the cache Redis (it
// accepts connections and never answers, as a hung server), then sends a
// burst: six fans each open the match's event page and hold a seat, all
// at once.
// Checks that every request still succeeds (event page 200, hold 201) and
// finishes quickly, far below REQUEST_TIMEOUT: each cache call gives up at
// its own 200 ms deadline, then the breaker opens and the calls skip Redis
// (dependency_breaker_open 1, skipped calls rising). The holds' seat-cache
// clears are skipped too, so the seat map may lag for up to its 60 s TTL
// (accepted, not checked). After the restore the breaker closes by itself.
func TestCacheRedisStalled(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())
	cacheLink := env.Link(t, e2e.LinkCacheRedis)
	fans := env.NewFans(t, 6)
	tickets := env.OnSaleTickets(t, e2e.EventMatch, len(fans))
	matchPage := fmt.Sprintf("/api/v1/events/%d", e2e.EventMatch)
	env.Anonymous().Get(t, matchPage).Expect(t, 200)
	expectCacheGets(t, env, fans[0])

	cacheLink.Stall()

	type outcome struct {
		page, hold int
		took       time.Duration
		err        error
	}
	outcomes := make([]outcome, len(fans))
	e2e.Together(len(fans), func(i int) {
		start := time.Now()
		page, err := fans[i].Send("GET", matchPage, nil)
		if err != nil {
			outcomes[i].err = err
			return
		}
		hold, err := fans[i].Send("POST", "/api/v1/holds", map[string]any{"event_id": e2e.EventMatch, "ticket_ids": []int64{tickets[i]}})
		if err != nil {
			outcomes[i].err = err
			return
		}
		outcomes[i] = outcome{page: page.Status, hold: hold.Status, took: time.Since(start)}
	})
	for i, o := range outcomes {
		switch {
		case o.err != nil:
			t.Errorf("fan %d: %v", i, o.err)
		case o.page != 200 || o.hold != 201:
			t.Errorf("fan %d: event page %d, hold %d; want 200 and 201", i, o.page, o.hold)
		case o.took > 6*time.Second:
			// Two requests, each a few cache calls of at most 200 ms before
			// the breaker opens; a loaded CI machine gets room, a request
			// waiting on the stalled Redis would take its whole 14 s.
			t.Errorf("fan %d: the event page and the hold took %s; want each cache call cut at 200 ms", i, o.took)
		}
	}
	e2e.Eventually(t, breakerWait, func() bool {
		fans[0].Get(t, "/api/v1/me").Expect(t, 200)
		return env.Metric(t, "api", "dependency_breaker_open", "breaker", "cache_redis") == 1
	}, "the cache breaker to open on the stalled calls")
	expectNoCacheGets(t, env, fans[0])
	if skipped := env.Metric(t, "api", "dependency_breaker_skipped_calls_total", "breaker", "cache_redis"); skipped == 0 {
		t.Error("no call skipped while the breaker is open")
	}

	cacheLink.Restore()

	e2e.Eventually(t, breakerWait, func() bool {
		fans[0].Get(t, "/api/v1/me").Expect(t, 200)
		return env.Metric(t, "api", "dependency_breaker_open", "breaker", "cache_redis") == 0
	}, "the cache breaker to close after the restore")
}

// cacheGetsSince counts the API's cache GET spans started since start.
// The tracing hook sits behind the breaker (a skipped call never reaches
// it), so each one is a GET that was really sent to the cache Redis. The
// session read is a GET; the calls that bypass the breaker (PING, the
// session markers' SET and DEL) aren't.
func cacheGetsSince(env *e2e.Env, start time.Time) int {
	n := 0
	for _, s := range env.Spans("api") {
		if s.Name() == "cache GET" && !s.StartTime().Before(start) {
			n++
		}
	}
	return n
}

// expectCacheGets checks that the fan's GET /me reads the session cache
// with a GET the test sees, so expectNoCacheGets can fail.
func expectCacheGets(t *testing.T, env *e2e.Env, fan *e2e.Fan) {
	t.Helper()
	start := time.Now()
	fan.Get(t, "/api/v1/me").Expect(t, 200)
	if cacheGetsSince(env, start) == 0 {
		t.Fatal("GET /me sent no cache GET with the cache up: the skipped-calls check couldn't fail")
	}
}

// expectNoCacheGets sends five of the fan's GET /me while the cache
// breaker is open and checks that at most one session read reached Redis:
// the breaker's probe, sent once its 5 s cool-down ends (at most once in a
// window this short). A breaker that counted calls as skipped but still
// sent them would send five.
func expectNoCacheGets(t *testing.T, env *e2e.Env, fan *e2e.Fan) {
	t.Helper()
	start := time.Now()
	for range 5 {
		fan.Get(t, "/api/v1/me").Expect(t, 200)
	}
	time.Sleep(300 * time.Millisecond) // a GET sent to a stalled Redis ends (its span with it) at its 200 ms deadline
	if n := cacheGetsSince(env, start); n > 1 {
		t.Errorf("%d cache GETs reached Redis in five requests with the breaker open; want at most the one probe", n)
	}
}
