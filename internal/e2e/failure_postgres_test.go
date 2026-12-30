package e2e_test

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 7, Postgres (cases 5, 6 and 7, docs/api-design.md 7.4): its
// connections ended, the database unreachable for a few seconds, a due
// hold's row locked by another transaction.

// TestPostgresConnectionsKilled ends the API's database connections twice,
// as a Postgres restart or a failover would, and measures what it costs.
// pgx pings a pooled connection idle for over a second before handing it
// out (pgxpool's default ShouldPing), and drops it when the ping fails:
//   - killed after more than a second idle: no request fails;
//   - killed right after a burst (each connection used within the last
//     second): each such connection fails the one request it is handed to
//     (a 500), at most as many as were killed, then every request succeeds.
//
// The numbers are logged (go test -v). Then the worker's connections are
// ended: a run may fail once on one of them (logged), and the next one
// expires a due hold, its ok runs going on.
func TestPostgresConnectionsKilled(t *testing.T) {
	requireSessionCache(t)
	env := e2e.Start(t, e2e.WithLinks())
	// Each request on a killed connection is a 500 logged at ERROR, on
	// purpose (the cause depends on the platform: Postgres's 57P01, or the
	// socket closed).
	env.AllowErrors(failedOrdersRead)
	// A worker run on a connection used in its last second fails the same
	// way (the test's own metrics read uses one): its line is allowed too.
	env.AllowErrors(failedJobRun)
	fans := env.NewFans(t, 8)
	hold := fans[0].Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)

	// burst sends every fan's GET /orders at once, so the pool opens a
	// connection for most of them; each reads Postgres (orders aren't
	// cached).
	burst := func() {
		e2e.Together(len(fans), func(i int) { _, _ = fans[i].Send(http.MethodGet, "/api/v1/orders", nil) })
	}
	// inTurn sends n GET /orders one after another and returns how many
	// failed, with the statuses of those that did.
	inTurn := func(n int) (failed int, statuses []int) {
		for i := range n {
			r, err := fans[i%len(fans)].Send(http.MethodGet, "/api/v1/orders", nil)
			if err != nil {
				t.Fatalf("GET /orders: %v", err)
			}
			if r.Status != 200 {
				failed++
				statuses = append(statuses, r.Status)
			}
		}
		return failed, statuses
	}

	// 1. Killed while idle for over a second: every connection is pinged
	// before use, the dead ones dropped, so no request fails.
	burst()
	time.Sleep(1500 * time.Millisecond)
	idleKilled := env.KillDBConnections(t, "api")
	if idleKilled == 0 {
		t.Fatal("no API connection to end after the burst")
	}
	if failed, statuses := inTurn(20); failed != 0 {
		t.Errorf("connections killed after 1.5 s idle: %d of 20 requests failed %v; want none (pinged before use)", failed, statuses)
	}

	// 2. Killed right after use: idle under a second, not pinged.
	burst()
	recentKilled := env.KillDBConnections(t, "api")
	failed, statuses := inTurn(30)
	t.Logf("connections killed after 1.5 s idle: %d, requests failed: 0; killed right after a burst: %d, requests failed: %d %v",
		idleKilled, recentKilled, failed, statuses)
	if failed > recentKilled {
		t.Errorf("%d requests failed for %d connections killed; want at most one each", failed, recentKilled)
	}
	for _, s := range statuses {
		if s != 500 {
			t.Errorf("a request on a killed connection answered %d; want 500", s)
		}
	}
	if failed, statuses := inTurn(10); failed != 0 {
		t.Errorf("after the dead connections were dropped: %d of 10 requests failed %v; want none", failed, statuses)
	}
	if got := env.Metric(t, "api", "http_requests_total", "route", "/api/v1/orders", "code", "internal_error"); got != float64(failed) {
		t.Errorf("http_requests_total{code=internal_error} for /orders: %v; want the %d failures", got, failed)
	}

	// 3. The worker: its connections ended, its next run reconnects and
	// expires a due hold.
	runsOK := env.Metric(t, "worker", "worker_job_runs_total", "job_name", "hold-expiry", "result", "ok")
	runsFailed := env.Metric(t, "worker", "worker_job_runs_total", "job_name", "hold-expiry", "result", "error")
	if n := env.KillDBConnections(t, "worker"); n == 0 {
		t.Fatal("no worker connection to end")
	}
	env.ExpireHoldNow(t, hold.HoldID)
	e2e.Eventually(t, workerWait, func() bool {
		return env.Count(t, `SELECT count(*) FROM holds WHERE hold_id = $1 AND hold_status = 'expired'`, hold.HoldID) == 1
	}, "the worker to expire hold %d after its connections were ended", hold.HoldID)
	e2e.Eventually(t, workerWait, func() bool {
		return env.Metric(t, "worker", "worker_job_runs_total", "job_name", "hold-expiry", "result", "ok") > runsOK
	}, "an ok hold-expiry run after the worker's connections were ended")
	t.Logf("hold-expiry runs failed after the worker's connections were ended: %v",
		env.Metric(t, "worker", "worker_job_runs_total", "job_name", "hold-expiry", "result", "error")-runsFailed)
}

// failedOrdersRead matches the two ERROR lines of a GET /orders failing
// on the database: the error and the request's own line.
const failedOrdersRead = `msg="internal error" error="list orders: |msg=request method=GET path=/api/v1/orders route=/api/v1/orders status=500`

// failedJobRun matches a worker job's run failed by the outage itself,
// logged at ERROR by the job runner (internal/platform/jobs): its
// connection ended (57P01, a closed connection, EOF) or refused while the
// link is cut. A job failing for any other reason, or after the restore,
// still fails the test.
const failedJobRun = `msg="job run failed".*(57P01|conn closed|closed network connection|connection reset|connection refused|EOF|failed to connect)`

// requireSessionCache skips a Postgres case without REDIS_URL. Without the
// cache Redis every request reads its session from Postgres, so a killed
// or cut connection fails the session lookup (503, RequireUser) before the
// request's own read (500), and the counts the cases check change.
func requireSessionCache(t *testing.T) {
	t.Helper()
	if os.Getenv("REDIS_URL") == "" {
		t.Skip("REDIS_URL not set: sessions would be read from Postgres too")
	}
}

// postgresWait bounds the waits of TestPostgresDown: /readyz's answer is
// reused for a second, the worker's totals for 2 s, and a failed
// hold-expiry run waits 5 s before the next.
const postgresWait = 20 * time.Second

// TestPostgresDown cuts the API's and the worker's link to Postgres, a
// hold already made and then due. Checks that meanwhile /readyz is 503
// with the database down; that a fan's request fails with a 5xx, counted
// in http_requests_total under its route and code; that the worker's
// totals read fails (checkout_totals_read_failures_total rises) and its
// next hold-expiry run fails (worker_job_runs_total{result="error"}: it
// wakes up to 30 s apart, so the cut lasts until it has). After the
// restore nothing is stuck: /readyz is 200 again, the fan's requests
// succeed, no request is left in flight, and the hold is expired by the
// worker.
func TestPostgresDown(t *testing.T) {
	requireSessionCache(t)
	env := e2e.Start(t, e2e.WithLinks())
	// The fan's failed request is logged at ERROR, on purpose; /readyz's
	// 503 is a WARN (an expected outage), the worker's failed reads too.
	env.AllowErrors(failedOrdersRead)
	env.AllowErrors(failedJobRun) // every worker job that runs during the cut
	pg := env.Link(t, e2e.LinkPostgres)
	fan := env.NewFan(t)
	hold := fan.Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)
	fan.Get(t, "/api/v1/orders").Expect(t, 200)
	totalsFailures := env.Metric(t, "worker", "checkout_totals_read_failures_total")
	runsFailed := env.Metric(t, "worker", "worker_job_runs_total", "job_name", "hold-expiry", "result", "error")

	pg.Cut()

	e2e.Eventually(t, postgresWait, func() bool {
		ready := env.Readyz(t)
		return ready.Status == 503 && ready.Checks["database"] == "down"
	}, "/readyz to report the database down with a 503")
	failure := fan.Get(t, "/api/v1/orders")
	if failure.Status < 500 {
		t.Fatalf("GET /orders with Postgres down: %d; want a 5xx", failure.Status)
	}
	code := failure.Error(t).Code
	if n := env.Metric(t, "api", "http_requests_total", "route", "/api/v1/orders", "code", code); n < 1 {
		t.Errorf("http_requests_total{route=/api/v1/orders,code=%s}: %v; want the failure counted", code, n)
	}
	e2e.Eventually(t, postgresWait, func() bool {
		return env.Metric(t, "worker", "checkout_totals_read_failures_total") > totalsFailures
	}, "the worker's totals read to fail while Postgres is down")
	env.ExpireHoldNow(t, hold.HoldID) // due during the outage (written directly, not through the link)
	e2e.Eventually(t, workerWait, func() bool {
		return env.Metric(t, "worker", "worker_job_runs_total", "job_name", "hold-expiry", "result", "error") > runsFailed
	}, "a hold-expiry run to fail while Postgres is down")

	pg.Restore()

	e2e.Eventually(t, postgresWait, func() bool {
		ready := env.Readyz(t)
		return ready.Status == 200 && ready.Checks["database"] == "ok"
	}, "/readyz to report the database ok after the restore")
	fan.Get(t, "/api/v1/orders").Expect(t, 200)
	e2e.Eventually(t, workerWait, func() bool {
		return env.Count(t, `SELECT count(*) FROM holds WHERE hold_id = $1 AND hold_status = 'expired'`, hold.HoldID) == 1
	}, "the worker to expire hold %d, due during the outage", hold.HoldID)
	// This scrape is the only request in flight.
	if n := env.Metric(t, "api", "http_requests_in_flight"); n > 1 {
		t.Errorf("%v requests in flight after the restore; want none stuck", n)
	}
}

// TestDueHoldLocked keeps a due hold's row locked by another transaction
// (LockRows), as a stuck transaction would. Checks that the worker's
// expiry skips it (hold_expiry_holds_total{result="skipped"} rises), the
// hold still active, and that checkout_oldest_hold_past_expiry_seconds
// shows it waiting (above 0). Released, the hold expires at a later run
// and the gauge returns to 0.
func TestDueHoldLocked(t *testing.T) {
	env := e2e.Start(t, e2e.WithLinks())
	fan := env.NewFan(t)
	hold := fan.Hold(t, e2e.EventConcert, env.OnSaleTickets(t, e2e.EventConcert, 1)...)

	// Due, then locked: in that order (the lock would block the update),
	// with the worker stopped in between, so no run can expire the hold
	// before the lock is taken.
	if err := env.StopProgram(t, "worker"); err != nil {
		t.Fatalf("the worker's stop: %v", err)
	}
	env.ExpireHoldNow(t, hold.HoldID)
	release := env.LockRows(t, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE`, hold.HoldID)
	env.StartProgram(t, "worker") // a new process: its counters start at 0

	e2e.Eventually(t, workerWait, func() bool {
		return env.Metric(t, "worker", "hold_expiry_holds_total", "result", "skipped") > 0
	}, "the worker to skip locked hold %d", hold.HoldID)
	if n := env.Count(t, `SELECT count(*) FROM holds WHERE hold_id = $1 AND hold_status = 'active'`, hold.HoldID); n != 1 {
		t.Fatalf("the locked hold isn't active any more")
	}
	e2e.Eventually(t, postgresWait, func() bool {
		return env.Metric(t, "worker", "checkout_oldest_hold_past_expiry_seconds") > 0
	}, "the oldest-due gauge to show the locked hold")

	release()

	e2e.Eventually(t, workerWait, func() bool {
		return env.Count(t, `SELECT count(*) FROM holds WHERE hold_id = $1 AND hold_status = 'expired'`, hold.HoldID) == 1
	}, "the worker to expire hold %d once released", hold.HoldID)
	e2e.Eventually(t, postgresWait, func() bool {
		return env.Metric(t, "worker", "checkout_oldest_hold_past_expiry_seconds") == 0
	}, "the oldest-due gauge to return to 0")
}
