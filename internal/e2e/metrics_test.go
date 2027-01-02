package e2e_test

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Observability (Phase 2 step 3): each program serves its metrics on a
// port of its own.

// TestMetricsServed: the three programs run; a visitor reads the concert's
// event page twice and a made-up event once, and calls a path no route
// matches; fakepay's health check is called once. Checks that each
// program's /metrics answers with the Go runtime metrics; that the API
// counted the requests under their route pattern (never the raw path or
// the ID) with their status; that fakepay counted its own; and that
// /metrics isn't on the public API port.
func TestMetricsServed(t *testing.T) {
	env := e2e.Start(t)
	for _, program := range []string{"api", "worker", "fakepay"} {
		if n := env.Metric(t, program, "go_goroutines"); n <= 0 {
			t.Errorf("%s: go_goroutines = %v, want > 0", program, n)
		}
	}

	visitor := env.Anonymous()
	page := fmt.Sprintf("/api/v1/events/%d", e2e.EventConcert)
	visitor.Get(t, page).Expect(t, 200)
	visitor.Get(t, page).Expect(t, 200)
	visitor.Get(t, "/api/v1/events/999999999").Expect(t, 404)
	visitor.Get(t, "/no/such/path/42").Expect(t, 404)

	const route = "/api/v1/events/{event_id}"
	for status, want := range map[string]float64{"200": 2, "404": 1} {
		if got := env.Metric(t, "api", "http_requests_total", "method", "GET", "route", route, "status", status); got != want {
			t.Errorf("http_requests_total{GET %s %s} = %v, want %v", route, status, got, want)
		}
	}
	if got := env.Metric(t, "api", "http_request_duration_seconds", "method", "GET", "route", route, "status_class", "2xx"); got != 2 {
		t.Errorf("duration samples for the two 200s = %v, want 2", got)
	}
	if got := env.Metric(t, "api", "http_requests_total", "route", "unmatched", "status", "404"); got != 1 {
		t.Errorf("unmatched 404s = %v, want 1", got)
	}
	// No series under a raw path or an ID.
	for _, f := range env.Metrics(t, "api")["http_requests_total"].GetMetric() {
		for _, l := range f.GetLabel() {
			if l.GetName() == "route" && (l.GetValue() == page || l.GetValue() == "/no/such/path/42") {
				t.Errorf("a series labelled with the raw path %q", l.GetValue())
			}
		}
	}

	resp, err := http.Get(env.FakepayURL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := env.Metric(t, "fakepay", "http_requests_total", "method", "GET", "route", "/healthz", "status", "200"); got != 1 {
		t.Errorf("fakepay's /healthz count = %v, want 1", got)
	}

	visitor.Get(t, "/metrics").Expect(t, 404)
}

// TestMetricsDuringShutdown: a fan's POST /holds is held in flight (headers
// and half the body sent on a raw connection); the programs are told to
// stop; once the API refuses new connections, its /metrics is scraped.
// Checks that the scrape still answers, counting the request in flight,
// then that the request finishes (201) and every program stops cleanly:
// the metrics server stops after the API's own.
func TestMetricsDuringShutdown(t *testing.T) {
	env := e2e.Start(t)
	fan := env.NewFan(t)
	seat := env.OnSaleTickets(t, e2e.EventConcert, 1)[0]
	addr := apiAddr(t, env)

	body := fmt.Sprintf(`{"event_id":%d,"ticket_ids":[%d]}`, e2e.EventConcert, seat)
	half := len(body) / 2
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	head := "POST /api/v1/holds HTTP/1.1\r\nHost: " + addr + "\r\nOrigin: " + e2e.Origin + "\r\n" +
		"Cookie: " + fan.CookieHeader() + "\r\nContent-Type: application/json\r\n" +
		fmt.Sprintf("Content-Length: %d\r\n", len(body)) + "Connection: close\r\n\r\n"
	if _, err := conn.Write([]byte(head + body[:half])); err != nil {
		t.Fatal(err)
	}
	e2e.Eventually(t, 5*time.Second, func() bool {
		return env.Metric(t, "api", "http_requests_in_flight") == 1
	}, "the half-sent request to be in flight")

	stopped := env.StopAsync()
	e2e.Eventually(t, 5*time.Second, func() bool {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return false
		}
		return true
	}, "the API to refuse new connections")
	if n := env.Metric(t, "api", "http_requests_in_flight"); n != 1 {
		t.Errorf("in flight during the shutdown: %v, want 1", n)
	}

	if _, err := conn.Write([]byte(body[half:])); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Errorf("the request in flight got %d, want 201", resp.StatusCode)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("stop: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the programs didn't stop")
	}
}

// TestBusinessAndDependencyMetrics: the three programs run. A fan holds a
// ticket, tries a second hold for the same event, then buys the first on
// fakepay's page. Checks the 3b metrics: every program's database pool;
// each breaker registered and closed (skipped without its Redis); the
// refused hold counted under its error code; the order, its ticket and
// the webhook's event counted once, and no refund owed (the series there
// at zero); the worker's checkout totals, read from Postgres at the
// scrape; every job's runs counted, none failed or timed out.
func TestBusinessAndDependencyMetrics(t *testing.T) {
	env := e2e.Start(t)
	for _, program := range []string{"api", "worker", "fakepay"} {
		if n := env.Metric(t, program, "db_pool_max_connections"); n <= 0 {
			t.Errorf("%s: db_pool_max_connections = %v, want > 0", program, n)
		}
	}
	closed := func(t *testing.T, program, breaker string) {
		t.Helper()
		open, ok := env.MetricFound(t, program, "dependency_breaker_open", "breaker", breaker)
		if !ok {
			t.Errorf("%s: breaker %s not registered", program, breaker)
		} else if open != 0 {
			t.Errorf("%s: breaker %s open = %v, want 0", program, breaker, open)
		}
	}
	t.Run("cache breaker", func(t *testing.T) {
		if env.CacheRedisURL == "" {
			t.Skip("REDIS_URL unset: no cache Redis, no breaker")
		}
		closed(t, "api", "cache_redis")
		closed(t, "worker", "cache_redis")
	})
	t.Run("rate limit breakers", func(t *testing.T) {
		if env.LimitsRedisURL == "" {
			t.Skip("RATE_LIMIT_REDIS_URL unset: limits in memory, no breakers")
		}
		for _, b := range []string{"ratelimit_limiter", "ratelimit_login_lockout", "ratelimit_login_ceiling",
			"ratelimit_password_changes", "ratelimit_password_checks", "ratelimit_presale_codes"} {
			closed(t, "api", b)
		}
	})

	fan := env.NewFan(t)
	tickets := env.OnSaleTickets(t, e2e.EventConcert, 2)
	hold := fan.Hold(t, e2e.EventConcert, tickets[0])
	fan.Post(t, "/api/v1/holds", map[string]any{"event_id": e2e.EventConcert, "ticket_ids": []int64{tickets[1]}}).
		ExpectError(t, 409, "hold_exists")
	if got := env.Metric(t, "api", "http_requests_total", "route", "/api/v1/holds", "status", "409", "code", "hold_exists"); got != 1 {
		t.Errorf("refused holds counted under hold_exists = %v, want 1", got)
	}
	if got := env.Metric(t, "api", "http_requests_total", "route", "/api/v1/holds", "status", "201", "code", ""); got != 1 {
		t.Errorf("holds created, with no code = %v, want 1", got)
	}
	e2e.Eventually(t, 5*time.Second, func() bool {
		return env.Metric(t, "worker", "checkout_active_holds") == 1
	}, "the worker's total of active holds to show the fan's")

	payment := fan.StartPayment(t, hold.HoldID)
	env.Fakepay.Complete(t, payment.SessionID(), e2e.Pay{})
	fan.WaitForPayment(t, payment.PaymentID, "succeeded")
	// The payment's status is committed before the webhook's counts are
	// recorded (after the commit and the seat cache's clear), so a scrape
	// right after it can come too early.
	e2e.Eventually(t, 5*time.Second, func() bool {
		return env.Metric(t, "api", "payment_webhook_events_total", "type", "payment.succeeded", "result", "processed") >= 1 &&
			env.Metric(t, "api", "orders_created_total") >= 1
	}, "the webhook's event and the order to be counted")
	for _, c := range []struct {
		name   string
		labels []string
		want   float64
	}{
		{"orders_created_total", nil, 1},
		{"tickets_sold_total", nil, 1},
		{"payment_webhook_events_total", []string{"type", "payment.succeeded", "result", "processed"}, 1},
		{"refunds_owed_total", nil, 0},
	} {
		got, ok := env.MetricFound(t, "api", c.name, c.labels...)
		if !ok {
			t.Errorf("api: no %s%v series", c.name, c.labels)
		} else if got != c.want {
			t.Errorf("api: %s%v = %v, want %v", c.name, c.labels, got, c.want)
		}
	}
	// One read of the totals answers the scrapes for 2 s (totalsMaxAge):
	// polled, since the scrape before the purchase may still answer.
	e2e.Eventually(t, 5*time.Second, func() bool {
		return env.Metric(t, "worker", "checkout_active_holds") == 0
	}, "the worker's total of active holds to drop to 0 after the purchase")
	if got := env.Metric(t, "worker", "checkout_totals_read_failures_total"); got != 0 {
		t.Errorf("worker: totals read failures = %v, want 0", got)
	}

	// Every job runs at once when the worker starts: each one's runs are
	// counted, so each is wrapped.
	jobs := []string{"hold-expiry", "refunds", "session-cleanup", "org-session-cleanup"}
	if env.CacheRedisURL != "" {
		jobs = append(jobs, "warm-cache")
	}
	for _, job := range jobs {
		e2e.Eventually(t, 10*time.Second, func() bool {
			return env.Metric(t, "worker", "worker_job_runs_total", "job_name", job, "result", "ok") > 0
		}, "a successful "+job+" run to be counted")
		// WorkerJobNotSucceeding compares the last success with the job's
		// interval: every job must export one (3d's fixes, item 4).
		if got, ok := env.MetricFound(t, "worker", "worker_job_interval_seconds", "job_name", job); !ok || got <= 0 {
			t.Errorf("worker: worker_job_interval_seconds{job_name=%q} = %v (found %v), want > 0", job, got, ok)
		}
	}
	for _, result := range []string{"error", "timeout"} {
		if got := env.Metric(t, "worker", "worker_job_runs_total", "result", result); got != 0 {
			t.Errorf("worker: job runs with result %s = %v, want 0", result, got)
		}
	}
}

// TestRulesAndDashboardsReadServedMetrics: the three programs run, the
// holds limit at 1 an hour; a fan buys a ticket and sends a second hold
// request, refused by that limit (a counter with labels, like
// rate_limit_refusals_total{rule}, is served only once something was
// counted). Checks that every metric name the alert rules and the
// dashboards read (observability/) is one a program serves, so renaming a
// metric in Go can't leave an alert or a panel silently empty: the rules'
// own tests (promtool) run on made-up series and wouldn't see it (3e, X1
// A). Names only, not labels. Exempt: what Prometheus, the Redis
// exporters and k6 make (up, ALERTS, redis_*, k6_*: the Load test
// dashboard's, step 4e).
func TestRulesAndDashboardsReadServedMetrics(t *testing.T) {
	exprs, err := e2e.ObservabilityExprs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	env := e2e.Start(t, e2e.Settings{"RATE_LIMIT_HOLDS": "1/1h"})
	fan := env.NewFan(t)
	tickets := env.OnSaleTickets(t, e2e.EventConcert, 2)
	hold := fan.Hold(t, e2e.EventConcert, tickets[0])
	fan.Post(t, "/api/v1/holds", map[string]any{"event_id": e2e.EventConcert, "ticket_ids": []int64{tickets[1]}}).
		ExpectError(t, 429, "rate_limited")
	payment := fan.StartPayment(t, hold.HoldID)
	env.Fakepay.Complete(t, payment.SessionID(), e2e.Pay{})
	fan.WaitForPayment(t, payment.PaymentID, "succeeded")
	e2e.Eventually(t, 5*time.Second, func() bool {
		return env.Metric(t, "api", "orders_created_total") >= 1
	}, "the order to be counted")

	// The names the rules and dashboards read, but those no program serves
	// by design (Prometheus's own, the exporters' and k6's, not run here).
	wanted := map[string][]string{} // name -> where
	for _, e := range exprs {
		for _, name := range e2e.MetricNames(e.Expr) {
			if name == "up" || name == "ALERTS" || strings.HasPrefix(name, "redis_") || strings.HasPrefix(name, "k6_") {
				continue
			}
			wanted[name] = append(wanted[name], e.Source+": "+e.Expr)
		}
	}
	// Some families appear only after a job's first run or success (the
	// worker's), so the programs are read until they serve every name, for
	// a few seconds, rather than once.
	var missing []string
	deadline := time.Now().Add(10 * time.Second)
	for {
		served := servedNames(t, env)
		missing = missing[:0]
		for name := range wanted {
			if !served[name] {
				missing = append(missing, name)
			}
		}
		if len(missing) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	slices.Sort(missing)
	for _, name := range missing {
		t.Errorf("%s is read by, and no program serves it:\n  %s", name, strings.Join(wanted[name], "\n  "))
	}
}

// servedNames is every series name the three programs serve now: each
// family's name, and for a histogram or a summary the names of its
// series (_bucket, _count, _sum), which is what PromQL reads.
func servedNames(t *testing.T, env *e2e.Env) map[string]bool {
	t.Helper()
	served := map[string]bool{}
	for _, program := range []string{"api", "worker", "fakepay"} {
		for name, family := range env.Metrics(t, program) {
			served[name] = true
			var suffixes []string
			switch family.GetType() {
			case dto.MetricType_HISTOGRAM, dto.MetricType_GAUGE_HISTOGRAM:
				suffixes = []string{"_bucket", "_count", "_sum"}
			case dto.MetricType_SUMMARY:
				suffixes = []string{"_count", "_sum"}
			}
			for _, suffix := range suffixes {
				served[name+suffix] = true
			}
		}
	}
	return served
}
