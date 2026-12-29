package worker

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/jobs"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// Job run results, the result label of worker_job_runs_total.
const (
	runOK    = "ok"    // the run returned no error
	runError = "error" // it returned an error (logged at ERROR by the runner)
	// runTimeout: the run reached its own time limit (its context's
	// deadline) and returned that deadline's error. A hold-expiry run that
	// reaches its limit while still expiring holds (a backlog) returns no
	// error, so it is ok, not a timeout (3b final fixes, item 1). The
	// runner logs a timeout at ERROR like any failure; it is a
	// result of its own so a hung job can be told from a failing one, and
	// 3d's alerts count error and timeout together (owner's decision (b),
	// 2026-12-27).
	runTimeout = "timeout"
	// runStopped: the shutdown cancelled the run (the same condition as
	// jobs.runOnce's "stopped by shutdown", logged at Info:
	// jobs.CancellationError).
	runStopped = "stopped"
	runPanic   = "panic" // it panicked (the runner recovers and logs it)
)

// runResults are every result label value, created at zero for each job.
var runResults = []string{runOK, runError, runTimeout, runStopped, runPanic}

// jobBuckets are the run durations' histogram buckets: from a run with
// nothing to do (milliseconds) to one at its time limit (a minute).
var jobBuckets = []float64{.005, .025, .1, .25, 1, 2.5, 10, 30, 60}

// workerMetrics are the worker's own metrics (Phase 2 step 3b): every
// job's runs, and what each run did. A nil *workerMetrics records nothing
// (the unit tests of the run functions pass nil).
type workerMetrics struct {
	runs     *prometheus.CounterVec   // worker_job_runs_total{job_name,result}
	duration *prometheus.HistogramVec // worker_job_run_duration_seconds{job_name}
	lastOK   *prometheus.GaugeVec     // worker_job_last_success_timestamp_seconds{job_name}
	interval *prometheus.GaugeVec     // worker_job_interval_seconds{job_name}
	holds    *prometheus.CounterVec   // hold_expiry_holds_total{result}
	tickets  prometheus.Counter       // hold_expiry_tickets_freed_total
	refunds  *prometheus.CounterVec   // refund_attempts_total{result}
	sessions *prometheus.CounterVec   // sessions_deleted_total{job_name}
	warm     *prometheus.CounterVec   // cache_warm_refreshes_total{result}
}

// newWorkerMetrics registers the worker's metrics in reg. Every label
// value they use is created at zero for each job in jobNames, so a rate
// or an alert works from the first scrape, before anything happened.
//
// The job label is job_name, not job: Prometheus sets job on every series
// it scrapes (the scrape's name), and a series' own job label would be
// renamed exported_job.
func newWorkerMetrics(reg prometheus.Registerer, jobNames ...string) *workerMetrics {
	m := &workerMetrics{
		runs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "worker_job_runs_total",
			Help: "Job runs, by job and result: ok, error, timeout (the run reached its own time limit and failed for it; a hold-expiry run still expiring holds at its limit, a backlog, is ok), stopped (cancelled by the shutdown), panic.",
		}, []string{"job_name", "result"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "worker_job_run_duration_seconds",
			Help:    "How long job runs took, whatever their result (panics included).",
			Buckets: jobBuckets,
		}, []string{"job_name"}),
		lastOK: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "worker_job_last_success_timestamp_seconds",
			Help: "When each job's latest run without an error ended (Unix time); absent until its first.",
		}, []string{"job_name"}),
		interval: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "worker_job_interval_seconds",
			Help: "The longest expected time between two of a job's runs ending: its interval for the periodic jobs, its longest wait plus its run's time limit for the scheduled ones. The WorkerJobNotSucceeding alert fires when the last success is older than three of these.",
		}, []string{"job_name"}),
		holds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "hold_expiry_holds_total",
			Help: "Holds the expiry job handled: expired, failed (left for the next run), skipped (locked).",
		}, []string{"result"}),
		tickets: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "hold_expiry_tickets_freed_total",
			Help: "Tickets the expired holds gave back.",
		}),
		refunds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "refund_attempts_total",
			Help: "Refunds the refunds job tried, by outcome.",
		}, []string{"result"}),
		sessions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sessions_deleted_total",
			Help: "Expired sessions the cleanup jobs deleted: fan sessions by session-cleanup, organizer sessions by org-session-cleanup.",
		}, []string{"job_name"}),
		warm: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cache_warm_refreshes_total",
			Help: "Cache entries the warm-cache job refreshed (refreshed), found still fresh (fresh), or failed to refresh (failed).",
		}, []string{"result"}),
	}
	reg.MustRegister(m.runs, m.duration, m.lastOK, m.interval, m.holds, m.tickets, m.refunds, m.sessions, m.warm)
	for _, job := range jobNames {
		for _, result := range runResults {
			m.runs.WithLabelValues(job, result)
		}
		m.duration.WithLabelValues(job)
	}
	for _, r := range []string{"expired", "failed", "skipped"} {
		m.holds.WithLabelValues(r)
	}
	for _, r := range []string{"refunded", "waiting", "unavailable", "unauthorized", "given_up", "failed"} {
		m.refunds.WithLabelValues(r)
	}
	for _, job := range []string{"session-cleanup", "org-session-cleanup"} {
		m.sessions.WithLabelValues(job)
	}
	for _, r := range []string{"refreshed", "fresh", "failed"} {
		m.warm.WithLabelValues(r)
	}
	return m
}

// setIntervals exports each job's longest expected gap between two runs
// ending (jobIntervals), for the WorkerJobNotSucceeding alert (3d fixes,
// item 4).
func (m *workerMetrics) setIntervals(intervals map[string]time.Duration) {
	for job, d := range intervals {
		m.interval.WithLabelValues(job).Set(d.Seconds())
	}
}

// every wraps a RunEvery job's function to count its runs.
func (m *workerMetrics) every(job string, fn func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		run := m.begin(job)
		defer run.recordPanic()
		err := fn(ctx)
		run.end(ctx, err)
		return err
	}
}

// scheduled wraps a RunScheduled job's function to count its runs.
func (m *workerMetrics) scheduled(job string, fn func(context.Context) (time.Duration, error)) func(context.Context) (time.Duration, error) {
	return func(ctx context.Context) (time.Duration, error) {
		run := m.begin(job)
		defer run.recordPanic()
		wait, err := fn(ctx)
		run.end(ctx, err)
		return wait, err
	}
}

// jobRun is one run of a job being measured.
type jobRun struct {
	m     *workerMetrics // nil: nothing is recorded
	job   string
	began time.Time
}

// begin starts timing one run of job.
func (m *workerMetrics) begin(job string) jobRun {
	return jobRun{m: m, job: job, began: time.Now()}
}

// end records a run that returned: its duration and its result. ctx is
// the run's own context (the runner's, with the run's deadline), so its
// error says why the run ended early: Canceled when the shutdown
// cancelled it (stopped, as jobs.runOnce decides), DeadlineExceeded when
// the run reached its own time limit (timeout). Each needs the run's error
// to match: for stopped, a cancellation as jobs.CancellationError sees it
// (context.Canceled, or the timeout pgx reports for a query cancelled
// mid-write), for timeout the deadline. Any other error is the run's own
// failure even when its context ended meanwhile, and so is a deadline
// inside the run (a query's) with the run's context still alive.
func (r jobRun) end(ctx context.Context, err error) {
	if r.m == nil {
		return
	}
	r.m.duration.WithLabelValues(r.job).Observe(time.Since(r.began).Seconds())
	switch {
	case err == nil:
		r.m.runs.WithLabelValues(r.job, runOK).Inc()
		r.m.lastOK.WithLabelValues(r.job).SetToCurrentTime()
	case errors.Is(ctx.Err(), context.Canceled) && jobs.CancellationError(err):
		r.m.runs.WithLabelValues(r.job, runStopped).Inc()
	case errors.Is(ctx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded):
		r.m.runs.WithLabelValues(r.job, runTimeout).Inc()
	default:
		r.m.runs.WithLabelValues(r.job, runError).Inc()
	}
}

// recordPanic, deferred by the wrappers, counts a run that panicked, with
// its duration, then lets the panic go on to the runner (which recovers
// and logs it).
func (r jobRun) recordPanic() {
	if p := recover(); p != nil {
		if r.m != nil {
			r.m.duration.WithLabelValues(r.job).Observe(time.Since(r.began).Seconds())
			r.m.runs.WithLabelValues(r.job, runPanic).Inc()
		}
		panic(p)
	}
}

// expired records what a hold-expiry run did.
func (m *workerMetrics) expired(r checkout.ExpiryResult) {
	if m == nil {
		return
	}
	m.holds.WithLabelValues("expired").Add(float64(r.Expired))
	m.holds.WithLabelValues("failed").Add(float64(r.Failed))
	m.holds.WithLabelValues("skipped").Add(float64(r.Skipped))
	m.tickets.Add(float64(r.Tickets))
}

// refunded records what a refunds run did.
func (m *workerMetrics) refunded(r checkout.RefundResult) {
	if m == nil {
		return
	}
	m.refunds.WithLabelValues("refunded").Add(float64(r.Refunded))
	m.refunds.WithLabelValues("waiting").Add(float64(r.Waiting))
	m.refunds.WithLabelValues("unavailable").Add(float64(r.Unavailable))
	m.refunds.WithLabelValues("unauthorized").Add(float64(r.Unauthorized))
	m.refunds.WithLabelValues("given_up").Add(float64(r.GivenUp))
	m.refunds.WithLabelValues("failed").Add(float64(r.Failed))
}

// deleted records what a run of the session cleanup job deleted.
func (m *workerMetrics) deleted(job string, r auth.CleanupResult) {
	if m == nil {
		return
	}
	m.sessions.WithLabelValues(job).Add(float64(r.Deleted))
}

// warmed records what a warm-cache run did.
func (m *workerMetrics) warmed(refreshed, fresh, failed int) {
	if m == nil {
		return
	}
	m.warm.WithLabelValues("refreshed").Add(float64(refreshed))
	m.warm.WithLabelValues("fresh").Add(float64(fresh))
	m.warm.WithLabelValues("failed").Add(float64(failed))
}

// totalsReadTimeout bounds the totals' query, well under Prometheus's
// scrape timeout (10 s by default).
const totalsReadTimeout = time.Second

// totalsMaxAge is how long one read of the totals answers every scrape
// (3b final fixes, item 2): two Prometheus servers, or a person reading
// /metrics, don't each run the query.
const totalsMaxAge = 2 * time.Second

// totalsReader is what the totals collector needs of a checkout.Repository
// (a fake in tests).
type totalsReader interface {
	Totals(ctx context.Context, policy checkout.TotalsPolicy) (checkout.Totals, error)
}

var (
	activeHoldsDesc = prometheus.NewDesc("checkout_active_holds",
		"Holds active now and not yet past their expiry.", nil, nil)
	holdsPastExpiryDesc = prometheus.NewDesc("checkout_holds_past_expiry",
		"Holds still active past their expiry and due (a hold whose payment is in progress isn't, until PAYMENT_EXPIRY_GRACE after its session ended): the hold-expiry job is behind or stuck (a few for seconds is normal).", nil, nil)
	oldestPastExpiryDesc = prometheus.NewDesc("checkout_oldest_hold_past_expiry_seconds",
		"How long the oldest of checkout_holds_past_expiry has been due, in seconds: since its expiry, or since a payment stopped holding it (its grace ended, or it failed) if later; 0 when none. The HoldsPastExpiry alert fires above 60.", nil, nil)
	paymentsInProgressDesc = prometheus.NewDesc("checkout_payments_in_progress",
		"Payments pending with a checkout page whose session hasn't ended: fans who may be paying now.", nil, nil)
	refundsOwedDesc = prometheus.NewDesc("checkout_refunds_owed",
		"Refunds owed now and not given up on.", nil, nil)
	refundsOverdueDesc = prometheus.NewDesc("checkout_refunds_overdue",
		"Refunds owed for longer than REFUND_ALERT_AFTER, not given up on.", nil, nil)
	refundsGivenUpDesc = prometheus.NewDesc("checkout_refunds_given_up",
		"Refunds given up on (refund_failed_at): a person must look.", nil, nil)
	totalsFailuresDesc = prometheus.NewDesc("checkout_totals_read_failures_total",
		"Reads of the checkout totals that failed (the checkout_* gauges are left out of the scrapes they answer).", nil, nil)
)

// totalsCollector reads checkout's current totals from Postgres for the
// scrapes (decided 2026-12-27, 3b: read at the scrape, so they are right
// after a restart and with several workers alike). One read answers every
// scrape for totalsMaxAge, and scrapes arriving while it runs wait for it
// instead of starting their own (3b final fixes, item 2): one query in
// flight at most. A failed read leaves the gauges out of the scrapes it
// answers (an alert then sees no data, not a wrong zero), counts one
// failure, and logs a warning at most once per 10 s.
type totalsCollector struct {
	repo   totalsReader
	policy checkout.TotalsPolicy
	now    func() time.Time // replaced in tests
	warn   *logging.Throttled

	// mu is held for a read and its keeping, so a scrape arriving during a
	// read waits, then finds the fresh result.
	mu       sync.Mutex
	readAt   time.Time // when the kept result was read; zero before the first
	totals   checkout.Totals
	err      error
	failures uint64
}

// totalsPolicy is the worker's settings the totals are judged by: the same
// REFUND_ALERT_AFTER as the overdue check and the same
// PAYMENT_EXPIRY_GRACE as the hold-expiry job, so a hold the job may not
// expire yet is never counted past its expiry.
func totalsPolicy(cfg config.WorkerConfig) checkout.TotalsPolicy {
	return checkout.TotalsPolicy{RefundAlertAfter: cfg.RefundAlertAfter, PaymentExpiryGrace: cfg.PaymentExpiryGrace}
}

// newTotalsCollector returns the collector, judging by policy
// (REFUND_ALERT_AFTER and PAYMENT_EXPIRY_GRACE).
func newTotalsCollector(repo totalsReader, policy checkout.TotalsPolicy) *totalsCollector {
	return &totalsCollector{repo: repo, policy: policy, now: time.Now,
		warn: logging.NewThrottled(logging.ThrottleEvery, time.Now)}
}

// Describe sends the totals' descriptions.
func (c *totalsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{activeHoldsDesc, holdsPastExpiryDesc, oldestPastExpiryDesc, paymentsInProgressDesc,
		refundsOwedDesc, refundsOverdueDesc, refundsGivenUpDesc, totalsFailuresDesc} {
		ch <- d
	}
}

// read returns the totals (read now, unless a read less than totalsMaxAge
// old answers) and the failures so far.
func (c *totalsCollector) read() (checkout.Totals, uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.readAt.IsZero() && c.now().Sub(c.readAt) < totalsMaxAge {
		return c.totals, c.failures, c.err
	}
	ctx, cancel := context.WithTimeout(context.Background(), totalsReadTimeout)
	defer cancel()
	c.totals, c.err = c.repo.Totals(ctx, c.policy)
	c.readAt = c.now()
	if c.err != nil {
		c.failures++
		c.warn.Warn(ctx, "metrics: reading the checkout totals failed; left out of the scrapes", "error", c.err)
	}
	return c.totals, c.failures, c.err
}

// Collect sends the totals, with the failure count.
func (c *totalsCollector) Collect(ch chan<- prometheus.Metric) {
	t, failures, err := c.read()
	if err == nil {
		for _, g := range []struct {
			desc  *prometheus.Desc
			value int64
		}{
			{activeHoldsDesc, t.ActiveHolds},
			{holdsPastExpiryDesc, t.HoldsPastExpiry},
			{paymentsInProgressDesc, t.PaymentsInProgress},
			{refundsOwedDesc, t.RefundsOwed},
			{refundsOverdueDesc, t.RefundsOverdue},
			{refundsGivenUpDesc, t.RefundsGivenUp},
		} {
			ch <- prometheus.MustNewConstMetric(g.desc, prometheus.GaugeValue, float64(g.value))
		}
		ch <- prometheus.MustNewConstMetric(oldestPastExpiryDesc, prometheus.GaugeValue, t.OldestPastExpiry.Seconds())
	}
	ch <- prometheus.MustNewConstMetric(totalsFailuresDesc, prometheus.CounterValue, float64(failures))
}
