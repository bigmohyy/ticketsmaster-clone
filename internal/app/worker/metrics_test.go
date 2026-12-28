package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// value returns the sum of the series of name whose labels include
// labels (counters' and gauges' values, histograms' sample counts), and
// whether any exists.
func value(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var sum float64
	found := false
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if !hasLabels(m, labels) {
				continue
			}
			found = true
			switch {
			case m.Counter != nil:
				sum += m.Counter.GetValue()
			case m.Gauge != nil:
				sum += m.Gauge.GetValue()
			case m.Histogram != nil:
				sum += float64(m.Histogram.GetSampleCount())
			}
		}
	}
	return sum, found
}

// scrape gathers reg once and returns each unlabelled series' value by
// name.
func scrape(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]float64{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			switch {
			case m.Counter != nil:
				out[f.GetName()] = m.Counter.GetValue()
			case m.Gauge != nil:
				out[f.GetName()] = m.Gauge.GetValue()
			}
		}
	}
	return out
}

func hasLabels(m *dto.Metric, want map[string]string) bool {
	have := map[string]string{}
	for _, l := range m.GetLabel() {
		have[l.GetName()] = l.GetValue()
	}
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// Every job's run counts exist at zero from the start, each result
// included, and so do the hold-expiry and cache-warming outcomes, so a
// rate or an alert has data before anything happened.
func TestWorkerMetricsStartAtZero(t *testing.T) {
	reg := prometheus.NewRegistry()
	newWorkerMetrics(reg, "hold-expiry", "refunds")
	for _, job := range []string{"hold-expiry", "refunds"} {
		for _, result := range []string{runOK, runError, runTimeout, runStopped, runPanic} {
			if got, ok := value(t, reg, "worker_job_runs_total", map[string]string{"job_name": job, "result": result}); !ok || got != 0 {
				t.Errorf("worker_job_runs_total{%s,%s} = %v (exists %v), want 0", job, result, got, ok)
			}
		}
	}
	for _, c := range []struct{ name, result string }{
		{"hold_expiry_holds_total", "expired"}, {"hold_expiry_holds_total", "failed"}, {"hold_expiry_holds_total", "skipped"},
		{"cache_warm_refreshes_total", "refreshed"}, {"cache_warm_refreshes_total", "fresh"}, {"cache_warm_refreshes_total", "failed"},
	} {
		if got, ok := value(t, reg, c.name, map[string]string{"result": c.result}); !ok || got != 0 {
			t.Errorf("%s{%s} = %v (exists %v), want 0", c.name, c.result, got, ok)
		}
	}
	if _, ok := value(t, reg, "worker_job_last_success_timestamp_seconds", map[string]string{"job_name": "refunds"}); ok {
		t.Error("a last success before any run")
	}
}

// Each run is counted under its result and timed, a panicking one
// included, and only a success sets the last success time. A run the
// shutdown cancelled is "stopped"; one that reached its own time limit is
// "timeout", not stopped; a panic is counted and still reaches the
// runner.
func TestWorkerMetricsRuns(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newWorkerMetrics(reg, "job", "failing-job")
	ok := m.every("job", func(context.Context) error { return nil })
	failing := m.every("job", func(context.Context) error { return errors.New("database down") })
	// Like a job waiting on a query: it returns its context's error.
	sched := m.scheduled("job", func(ctx context.Context) (time.Duration, error) {
		<-ctx.Done()
		return 0, fmt.Errorf("expire holds: %w", ctx.Err())
	})
	panicking := m.every("job", func(context.Context) error { panic("bug") })

	before := time.Now()
	if err := ok(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = failing(context.Background())
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sched(stopped); !errors.Is(err, context.Canceled) {
		t.Fatalf("the scheduled wrapper changed the error: %v", err)
	}
	limited, cancelLimited := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelLimited()
	if _, err := sched(limited); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the scheduled wrapper changed the error: %v", err)
	}
	func() {
		defer func() {
			if r := recover(); r != "bug" {
				t.Errorf("recovered %v, want the run's own panic", r)
			}
		}()
		_ = panicking(context.Background())
	}()

	for result, want := range map[string]float64{runOK: 1, runError: 1, runStopped: 1, runTimeout: 1, runPanic: 1} {
		if got, _ := value(t, reg, "worker_job_runs_total", map[string]string{"job_name": "job", "result": result}); got != want {
			t.Errorf("runs{%s} = %v, want %v", result, got, want)
		}
	}
	if got, _ := value(t, reg, "worker_job_run_duration_seconds", map[string]string{"job_name": "job"}); got != 5 {
		t.Errorf("durations observed = %v, want 5 (every run, the panic included)", got)
	}
	last, _ := value(t, reg, "worker_job_last_success_timestamp_seconds", map[string]string{"job_name": "job"})
	if last < float64(before.Unix()) {
		t.Errorf("last success %v, want at least %v", last, before.Unix())
	}

	// A job whose runs all failed, timed out or were stopped has no last
	// success.
	alwaysFailing := m.every("failing-job", func(ctx context.Context) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("database down")
	})
	_ = alwaysFailing(context.Background())
	_ = alwaysFailing(stopped)
	_ = alwaysFailing(limited)
	if v, ok := value(t, reg, "worker_job_last_success_timestamp_seconds", map[string]string{"job_name": "failing-job"}); ok {
		t.Errorf("a last success (%v) for a job that never succeeded", v)
	}
}

// A deadline inside the run (a query's) with the run's context still alive
// is an error, not a timeout: only the run's own time limit is.
func TestWorkerMetricsDeadlineInsideTheRunIsAnError(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newWorkerMetrics(reg, "job")
	run := m.every("job", func(context.Context) error { return context.DeadlineExceeded })
	_ = run(context.Background())
	if got, _ := value(t, reg, "worker_job_runs_total", map[string]string{"job_name": "job", "result": runError}); got != 1 {
		t.Errorf("runs{error} = %v, want 1", got)
	}
	if got, _ := value(t, reg, "worker_job_runs_total", map[string]string{"job_name": "job", "result": runTimeout}); got != 0 {
		t.Errorf("runs{timeout} = %v, want 0", got)
	}
}

// A run whose context ended but that failed for another reason is an
// error, not stopped or a timeout: the cancelled context with a database
// error, and the passed deadline with a cancellation that isn't it.
func TestWorkerMetricsOtherErrorsAfterTheContextEnded(t *testing.T) {
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	limited, cancelLimited := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelLimited()
	<-limited.Done()
	for _, c := range []struct {
		name string
		ctx  context.Context
		err  error
	}{
		{"cancelled, another error", stopped, errors.New("database down")},
		{"deadline passed, a cancellation", limited, context.Canceled},
	} {
		t.Run(c.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			m := newWorkerMetrics(reg, "job")
			_ = m.every("job", func(context.Context) error { return c.err })(c.ctx)
			for result, want := range map[string]float64{runError: 1, runStopped: 0, runTimeout: 0} {
				if got, _ := value(t, reg, "worker_job_runs_total", map[string]string{"job_name": "job", "result": result}); got != want {
					t.Errorf("runs{%s} = %v, want %v", result, got, want)
				}
			}
		})
	}
}

// A run the shutdown cancelled mid-query, whose error is the timeout pgx
// reports for a query cancelled while being written (CI, 2026-12-27), is
// stopped, not an error.
func TestWorkerMetricsShutdownMidWrite(t *testing.T) {
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	writeTimeout := fmt.Errorf("warm cache: list events opening soon: %w", fmt.Errorf("write failed: %w",
		&net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}))
	reg := prometheus.NewRegistry()
	m := newWorkerMetrics(reg, "warm-cache")
	_ = m.every("warm-cache", func(context.Context) error { return writeTimeout })(stopped)
	for result, want := range map[string]float64{runStopped: 1, runError: 0, runTimeout: 0} {
		if got, _ := value(t, reg, "worker_job_runs_total", map[string]string{"job_name": "warm-cache", "result": result}); got != want {
			t.Errorf("runs{%s} = %v, want %v", result, got, want)
		}
	}
}

// fakeWarmer is a cacheWarmer with a fixed answer.
type fakeWarmer struct {
	result catalog.WarmResult
	err    error
}

func (f fakeWarmer) WarmUpcoming(context.Context) (catalog.WarmResult, error) { return f.result, f.err }

// A warm-cache run records its refreshes (sale setups and layouts
// together), the layouts still fresh, and the failures, an unfinished
// run's included; the error goes back to the runner.
func TestWarmCacheRecords(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newWorkerMetrics(reg)
	if err := warmCache(context.Background(), fakeWarmer{result: catalog.WarmResult{Events: 2, EventSales: 2, Layouts: 1, LayoutsFresh: 3, Failed: 1}}, m); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("warm cache: connection refused")
	if err := warmCache(context.Background(), fakeWarmer{result: catalog.WarmResult{Events: 1, EventSales: 1}, err: boom}, m); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the warmer's", err)
	}
	for result, want := range map[string]float64{"refreshed": 4, "fresh": 3, "failed": 1} {
		if got, ok := value(t, reg, "cache_warm_refreshes_total", map[string]string{"result": result}); !ok || got != want {
			t.Errorf("cache_warm_refreshes_total{%s} = %v (exists %v), want %v", result, got, ok, want)
		}
	}
}

// What each run did is added to its job's counters, an unfinished run's
// counts included.
func TestWorkerMetricsJobResults(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newWorkerMetrics(reg)

	e := &fakeExpirer{result: checkout.ExpiryResult{Expired: 2, Tickets: 5, Failed: 1, Skipped: 3}, expireErr: errors.New("expire hold 3: boom")}
	_, _ = expireHolds(context.Background(), e, m)
	r := &fakeRefunder{result: checkout.RefundResult{Refunded: 1, Waiting: 2, Unavailable: 3, Unauthorized: 4, GivenUp: 5, Failed: 6}}
	_, _ = runRefunds(context.Background(), r, logging.NewThrottled(logging.ThrottleEvery, time.Now), m)
	_ = cleanSessions(context.Background(), "org-session-cleanup", "organizer sessions", fakeDeleter{result: auth.CleanupResult{Deleted: 7}}, m)

	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"hold_expiry_holds_total", map[string]string{"result": "expired"}, 2},
		{"hold_expiry_holds_total", map[string]string{"result": "failed"}, 1},
		{"hold_expiry_holds_total", map[string]string{"result": "skipped"}, 3},
		{"hold_expiry_tickets_freed_total", map[string]string{}, 5},
		{"refund_attempts_total", map[string]string{"result": "refunded"}, 1},
		{"refund_attempts_total", map[string]string{"result": "waiting"}, 2},
		{"refund_attempts_total", map[string]string{"result": "unavailable"}, 3},
		{"refund_attempts_total", map[string]string{"result": "unauthorized"}, 4},
		{"refund_attempts_total", map[string]string{"result": "given_up"}, 5},
		{"refund_attempts_total", map[string]string{"result": "failed"}, 6},
		{"sessions_deleted_total", map[string]string{"job_name": "org-session-cleanup"}, 7},
		{"sessions_deleted_total", map[string]string{"job_name": "session-cleanup"}, 0},
	} {
		if got, ok := value(t, reg, c.name, c.labels); !ok || got != c.want {
			t.Errorf("%s%v = %v (exists %v), want %v", c.name, c.labels, got, ok, c.want)
		}
	}
}

// fakeTotals is a totalsReader with a fixed answer.
type fakeTotals struct {
	totals      checkout.Totals
	err         error
	policy      checkout.TotalsPolicy
	hasDeadline bool
	calls       atomic.Int32
	// With entered set, each read signals it and then waits for release.
	entered, release chan struct{}
}

func (f *fakeTotals) Totals(ctx context.Context, policy checkout.TotalsPolicy) (checkout.Totals, error) {
	f.calls.Add(1)
	if f.entered != nil {
		f.entered <- struct{}{}
		<-f.release
	}
	f.policy = policy
	_, f.hasDeadline = ctx.Deadline()
	return f.totals, f.err
}

// The totals are read with REFUND_ALERT_AFTER and a time limit, and one
// read answers the scrapes for 2 s. A failed read leaves the gauges out of
// the scrapes it answers (no wrong zero), counts one failure and logs a
// warning; the next read after the database is back shows them again.
func TestTotalsCollector(t *testing.T) {
	logs := captureLogs(t)
	repo := &fakeTotals{totals: checkout.Totals{ActiveHolds: 4, HoldsPastExpiry: 6, OldestPastExpiry: 90500 * time.Millisecond,
		PaymentsInProgress: 2, RefundsOwed: 3, RefundsOverdue: 1, RefundsGivenUp: 5}}
	clock := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	c := newTotalsCollector(repo, checkout.TotalsPolicy{RefundAlertAfter: 6 * time.Hour, PaymentExpiryGrace: 2 * time.Minute})
	c.now = func() time.Time { return clock }
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)

	want := map[string]float64{
		"checkout_active_holds": 4, "checkout_holds_past_expiry": 6, "checkout_oldest_hold_past_expiry_seconds": 90.5, "checkout_payments_in_progress": 2,
		"checkout_refunds_owed": 3, "checkout_refunds_overdue": 1, "checkout_refunds_given_up": 5,
		"checkout_totals_read_failures_total": 0,
	}
	for name, v := range want {
		if got, ok := value(t, reg, name, map[string]string{}); !ok || got != v {
			t.Errorf("%s = %v (exists %v), want %v", name, got, ok, v)
		}
	}
	if n := repo.calls.Load(); n != 1 {
		t.Errorf("%d reads for %d scrapes within 2 s, want 1", n, len(want))
	}
	if want := (checkout.TotalsPolicy{RefundAlertAfter: 6 * time.Hour, PaymentExpiryGrace: 2 * time.Minute}); repo.policy != want || !repo.hasDeadline {
		t.Errorf("read with %+v, deadline %v; want %+v and a deadline", repo.policy, repo.hasDeadline, want)
	}

	repo.err = errors.New("checkout totals: connection refused")
	clock = clock.Add(totalsMaxAge)
	for range 3 { // three scrapes, one read
		got := scrape(t, reg)
		for name := range want {
			_, ok := got[name]
			if wantOK := name == "checkout_totals_read_failures_total"; ok != wantOK {
				t.Errorf("after a failed read, %s exists %v; want %v", name, ok, wantOK)
			}
		}
		if f := got["checkout_totals_read_failures_total"]; f != 1 {
			t.Errorf("failures = %v, want 1 (one read)", f)
		}
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "connection refused") {
		t.Errorf("no warning for the failed read: %s", logs)
	}

	repo.err = nil
	clock = clock.Add(totalsMaxAge)
	if got, ok := value(t, reg, "checkout_refunds_owed", map[string]string{}); !ok || got != 3 {
		t.Errorf("after the database is back: %v (exists %v), want 3", got, ok)
	}
	if n := repo.calls.Load(); n != 3 {
		t.Errorf("%d reads in all, want 3", n)
	}
}

// Scrapes arriving while a read runs wait for it instead of starting
// their own: one query for all of them.
func TestTotalsCollectorOneReadInFlight(t *testing.T) {
	repo := &fakeTotals{totals: checkout.Totals{ActiveHolds: 1}, entered: make(chan struct{}, 5), release: make(chan struct{})}
	reg := prometheus.NewRegistry()
	reg.MustRegister(newTotalsCollector(repo, checkout.TotalsPolicy{RefundAlertAfter: time.Hour}))

	const scrapes = 5
	results := make(chan float64, scrapes)
	for range scrapes {
		go func() {
			families, err := reg.Gather()
			if err != nil {
				results <- -1
				return
			}
			for _, f := range families {
				if f.GetName() == "checkout_active_holds" {
					results <- f.GetMetric()[0].GetGauge().GetValue()
					return
				}
			}
			results <- -1
		}()
	}
	<-repo.entered // the first read is running; the others queue behind it
	time.Sleep(50 * time.Millisecond)
	close(repo.release)
	for range scrapes {
		if got := <-results; got != 1 {
			t.Errorf("a scrape saw %v, want 1", got)
		}
	}
	if n := repo.calls.Load(); n != 1 {
		t.Errorf("%d reads for %d concurrent scrapes, want 1", n, scrapes)
	}
}

// The worker judges its totals by its own settings: the grace the
// hold-expiry job waits and the age the overdue check alerts at, read
// from the configuration (not defaults).
func TestTotalsPolicyFromTheConfig(t *testing.T) {
	cfg := config.WorkerConfig{RefundAlertAfter: 7 * time.Hour, PaymentExpiryGrace: 3*time.Minute + 5*time.Second}
	want := checkout.TotalsPolicy{RefundAlertAfter: 7 * time.Hour, PaymentExpiryGrace: 3*time.Minute + 5*time.Second}
	if got := totalsPolicy(cfg); got != want {
		t.Errorf("totalsPolicy = %+v, want %+v", got, want)
	}
}

// Each job's interval (3d fixes, item 4): the periodic jobs' own, the
// scheduled ones' longest wait plus their run's limit; exported per job
// for the WorkerJobNotSucceeding alert. A job with no interval is a bug.
func TestJobIntervals(t *testing.T) {
	cfg := config.WorkerConfig{SessionCleanupInterval: 2 * time.Hour}
	all := []string{"hold-expiry", "session-cleanup", "org-session-cleanup", "warm-cache", "refunds"}
	got := jobIntervals(cfg, all)
	want := map[string]time.Duration{
		"hold-expiry": 90 * time.Second, "refunds": 90 * time.Second, "warm-cache": time.Minute,
		"session-cleanup": 2 * time.Hour, "org-session-cleanup": 2 * time.Hour,
	}
	if len(got) != len(want) {
		t.Fatalf("intervals %v, want %v", got, want)
	}
	for job, d := range want {
		if got[job] != d {
			t.Errorf("%s: %v, want %v", job, got[job], d)
		}
	}
	if got := jobIntervals(cfg, []string{"hold-expiry"}); len(got) != 1 {
		t.Errorf("only the jobs asked for: %v", got)
	}
	defer func() {
		if recover() == nil {
			t.Errorf("a job with no interval didn't panic")
		}
	}()
	jobIntervals(cfg, []string{"new-job"})
}

func TestWorkerMetricsIntervals(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newWorkerMetrics(reg, "hold-expiry", "warm-cache")
	m.setIntervals(map[string]time.Duration{"hold-expiry": 90 * time.Second, "warm-cache": time.Minute})
	for job, want := range map[string]float64{"hold-expiry": 90, "warm-cache": 60} {
		if got, ok := value(t, reg, "worker_job_interval_seconds", map[string]string{"job_name": job}); !ok || got != want {
			t.Errorf("%s interval = %v (exists %v), want %v", job, got, ok, want)
		}
	}
}
