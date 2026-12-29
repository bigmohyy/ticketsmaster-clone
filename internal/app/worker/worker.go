// Package worker runs Ticketsmaster's background jobs. It is a separate
// process from the API, so background work never slows down requests, and
// each job runs once however many API servers there are. cmd/worker runs it;
// the end-to-end tests start it in their own process (docs/api-design.md,
// "Phase 2 design", step 2).
//
// Jobs:
//   - warm-cache: every minute, loads the seat maps (layout, sections and
//     sale setup) of events whose sale opens in the next 15 minutes into
//     Redis (needs REDIS_URL).
//   - session-cleanup: every SESSION_CLEANUP_INTERVAL (1h by default),
//     deletes expired fan sessions (Postgres only).
//   - org-session-cleanup: the same for organizer sessions (step 6), a
//     job of its own, with its own deadline and error log.
//   - hold-expiry: expires holds past their expiry and frees their
//     tickets, waking at the next expiry (at least 1 s, at most 30 s
//     apart); clears the freed sections' cached seat statuses when
//     REDIS_URL is set. A hold whose payment is in progress waits until
//     that session ended PAYMENT_EXPIRY_GRACE ago; its payment is then
//     failed with it.
//   - refunds: gives back the money that couldn't become an order, through
//     the payment provider (PAYMENT_PROVIDER_URL, PAYMENT_PROVIDER_API_KEY),
//     one refund at a time, each retried with a backoff (REFUND_RETRY_MIN
//     doubling to REFUND_RETRY_MAX); waking at the next one due (at least
//     1 s, at most 30 s apart); refunds owed past REFUND_ALERT_AFTER or
//     given up on are logged at ERROR, hourly. Not started without the
//     provider's API key.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/app"
	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/buildinfo"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/jobs"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/metrics"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
)

const (
	// warmInterval is how often the cache warming job runs.
	warmInterval = time.Minute
	// warmLead is how long before a sale opens its seat map is warmed. It
	// is much longer than warmInterval, so every sale is warmed several
	// times before it opens, even if a run or two fails.
	warmLead = 15 * time.Minute
	// holdExpiryTimeout is one hold-expiry run's deadline: each hold is one
	// short transaction, so a run that long has a hung query.
	holdExpiryTimeout = time.Minute
	// holdExpiryRetry is the wait after a failed hold-expiry run (Postgres
	// down): soon enough that holds are freed within seconds of its
	// return, rare enough that an outage logs 12 lines a minute, not 60.
	holdExpiryRetry = 5 * time.Second
	// holdExpirySkippedWait is the wait after a run whose only due holds
	// were skipped (their tickets locked past the lock timeout; decided
	// 2026-12-08, after review): those holds are still due, so the next
	// expiry would be "now", and runs every second would each wait the lock
	// timeout per locked hold again. A hold falling due meanwhile waits up
	// to these 5 s longer (Claude's call: the value).
	holdExpirySkippedWait = 5 * time.Second
	// refundsTimeout is one refunds run's deadline: several provider calls
	// (each at most config.PaymentProviderTimeout); a run stops claiming
	// when one more call wouldn't fit, and the next run goes on.
	refundsTimeout = time.Minute
	// refundsMinWait and refundsMaxWait bound the sleep between two
	// refunds runs: a refund falling due is tried within 30 s; a failing
	// run waits refundsRetry.
	refundsMinWait = time.Second
	refundsMaxWait = 30 * time.Second
	refundsRetry   = 5 * time.Second
)

// jobIntervals is, for each of jobNames, the longest expected time between
// two of its runs ending (worker_job_interval_seconds, 3d fixes, item 4):
// the interval for a RunEvery job (each run's deadline is its interval
// too, so its runs end at most two intervals apart); the longest wait plus
// the run's time limit for a RunScheduled one (a run can take its whole
// limit and still succeed, a hold-expiry backlog).
func jobIntervals(cfg config.WorkerConfig, jobNames []string) map[string]time.Duration {
	all := map[string]time.Duration{
		"hold-expiry":         checkout.ExpiryMaxWait + holdExpiryTimeout,
		"refunds":             refundsMaxWait + refundsTimeout,
		"warm-cache":          warmInterval,
		"session-cleanup":     cfg.SessionCleanupInterval,
		"org-session-cleanup": cfg.SessionCleanupInterval,
	}
	out := make(map[string]time.Duration, len(jobNames))
	for _, job := range jobNames {
		d, ok := all[job]
		if !ok {
			panic("worker: no interval for job " + job) // a bug in this file
		}
		out[job] = d
	}
	return out
}

// Run starts every job and runs until ctx is cancelled: a job's run in
// progress is cancelled too (it is not allowed to finish; see
// jobs.RunEvery), and Run returns once every job has. env.Ready is called
// with "" once the jobs have started.
func Run(ctx context.Context, env app.Env) error {
	if env.MetricsListener != nil {
		defer func() { _ = env.MetricsListener.Close() }() // closed already by its server's stop, unless setup failed
	}
	if err := env.Check(); err != nil {
		return err
	}
	// Only the worker's own settings: never the API's secrets.
	cfg, err := config.LoadWorker(env.Getenv)
	if err != nil {
		return err
	}

	logger := logging.New(cfg.Env, cfg.LogLevel, env.Stdout).With(
		"service", "worker",
		"env", cfg.Env,
		"version", buildinfo.Version(),
	)
	env.UseLogger(logger)

	// Traces (step 3c): set up first, so its stop, deferred first, runs
	// last, once every job has returned.
	tp, stopTracing, err := env.Tracing(ctx, logger, cfg.Tracing, "ticketsmaster-worker", cfg.Env)
	if err != nil {
		return err
	}
	defer stopTracing()

	poolOptions := database.DefaultOptions()
	poolOptions.AppName = "ticketsmaster-worker" // pg_stat_activity tells the programs apart (F3)
	poolOptions.Tracer = tracing.NewDBTracer(tp)
	pool, err := database.NewPool(ctx, cfg.DatabaseURL, poolOptions)
	if err != nil {
		return err
	}
	defer func() {
		pool.Close()
		logger.Info("database pool closed")
	}()

	// The worker's metrics (step 3): its own registry, the pool's
	// statistics and the cache breaker's read at each scrape.
	registry := metrics.NewRegistry()
	metrics.RegisterPool(registry, pool)

	// Each job runs in its own goroutine; wg waits for all of them to return
	// (their cancelled run included) before the resources above are closed.
	var wg sync.WaitGroup

	// Everything that can fail is built before any job starts (found in
	// review, 2026-11-30; build step 5 final nits, item 1): a job starts
	// its first run at once, so a setup step failing after it (a bad
	// REDIS_URL, a bad refund policy) would return and close the pool
	// under a running transaction. Nothing after the jobs start can fail.

	// seatCache clears the cached seat statuses of the sections whose
	// holds expired: a nil interface without Redis (nothing to clear).
	// warmer is nil without Redis too (no cache warming).
	var seatCache checkout.SeatCache
	var warmer *catalog.Warmer
	if cfg.RedisURL == "" {
		logger.Warn("REDIS_URL not set: cache warming is off, and expired holds' seat caches won't be cleared")
	} else {
		redisCache, err := cache.NewRedis(cfg.RedisURL)
		if err != nil {
			return err
		}
		redisCache.AddHook(tracing.NewRedisHook(tp, "cache"))
		defer func() {
			_ = redisCache.Close()
			logger.Info("redis connections closed")
		}()

		// The same repository and cache keys as the API, so what the worker
		// writes is exactly what the API reads.
		metrics.RegisterBreakers(registry, app.CacheBreaker(redisCache))
		repo := catalog.NewRepository(pool)
		warmer = catalog.NewWarmer(repo, catalog.NewCachedStore(repo, redisCache), time.Now, warmLead)
		seatCache = catalog.NewSectionTicketsForgetter(redisCache)
	}

	// Expired holds: Postgres first, so the job runs with or without Redis.
	expirer, err := checkout.NewExpirer(checkout.NewRepository(pool), seatCache, cfg.PaymentExpiryGrace)
	if err != nil {
		return err
	}
	// The refunds job (step 5, build step 5) needs the provider's key:
	// without it (allowed only with the default URL, outside production)
	// fakepay would refuse every refund.
	var refunder *checkout.Refunder
	if cfg.ProviderAPIKey == "" {
		logger.Warn("PAYMENT_PROVIDER_API_KEY is empty: the refunds job is off, so money owed back stays owed; set it to fakepay's FAKEPAY_API_KEY")
	} else {
		refunder, err = checkout.NewRefunder(checkout.NewRepository(pool),
			checkout.NewHTTPProvider("fakepay", cfg.ProviderURL, cfg.ProviderAPIKey, config.PaymentProviderTimeout).
				WithTransport(tracing.Transport(tp, "fakepay", nil)),
			checkout.RefundPolicy{
				RetryMin: cfg.RefundRetryMin, RetryMax: cfg.RefundRetryMax, AlertAfter: cfg.RefundAlertAfter,
				CallTimeout: config.PaymentProviderTimeout,
			})
		if err != nil {
			return err
		}
	}
	cleaner := auth.NewSessionCleaner(auth.NewRepository(pool), time.Now)
	orgCleaner := auth.NewOrgSessionCleaner(auth.NewRepository(pool), time.Now)

	// The jobs' metrics, and checkout's current totals read from Postgres
	// at each scrape (3b). Served on the worker's own port: the last setup
	// step that can fail. Stopped after every job has (below), so a scrape
	// during the shutdown still answers.
	jobNames := []string{"hold-expiry", "session-cleanup", "org-session-cleanup"}
	if warmer != nil {
		jobNames = append(jobNames, "warm-cache")
	}
	if refunder != nil {
		jobNames = append(jobNames, "refunds")
	}
	m := newWorkerMetrics(registry, jobNames...)
	m.setIntervals(jobIntervals(cfg, jobNames))
	w := jobWrappers{m: m, tp: tp}
	registry.MustRegister(newTotalsCollector(checkout.NewRepository(pool), totalsPolicy(cfg)))
	metricsLn, err := env.ListenMetrics(cfg.MetricsAddr, strconv.Itoa(cfg.MetricsPort))
	if err != nil {
		return err
	}
	stopMetrics := app.StartMetrics(logger, metricsLn, metrics.Handler(registry))

	// The jobs.
	if warmer != nil {
		wg.Go(func() {
			jobs.RunEvery(ctx, "warm-cache", warmInterval, w.every("warm-cache", func(ctx context.Context) error {
				return warmCache(ctx, warmer, m)
			}))
		})
	}
	wg.Go(func() {
		jobs.RunScheduled(ctx, "hold-expiry", jobs.Schedule{
			MinWait: checkout.ExpiryMinWait, MaxWait: checkout.ExpiryMaxWait, Timeout: holdExpiryTimeout,
		}, w.scheduled("hold-expiry", func(ctx context.Context) (time.Duration, error) {
			return expireHolds(ctx, expirer, m)
		}))
	})

	if refunder != nil {
		overdueFailures := logging.NewThrottled(logging.ThrottleEvery, time.Now)
		wg.Go(func() {
			jobs.RunScheduled(ctx, "refunds", jobs.Schedule{
				MinWait: refundsMinWait, MaxWait: refundsMaxWait, Timeout: refundsTimeout,
			}, w.scheduled("refunds", func(ctx context.Context) (time.Duration, error) {
				return runRefunds(ctx, refunder, overdueFailures, m)
			}))
		})
	}

	wg.Go(func() {
		jobs.RunEvery(ctx, "session-cleanup", cfg.SessionCleanupInterval, w.every("session-cleanup", func(ctx context.Context) error {
			return cleanSessions(ctx, "session-cleanup", "sessions", cleaner, m)
		}))
	})
	// Organizer sessions (step 6) in a job of their own: a slow or failing
	// fan cleanup never uses up their deadline, and each has its own error
	// line.
	wg.Go(func() {
		jobs.RunEvery(ctx, "org-session-cleanup", cfg.SessionCleanupInterval, w.every("org-session-cleanup", func(ctx context.Context) error {
			return cleanSessions(ctx, "org-session-cleanup", "organizer sessions", orgCleaner, m)
		}))
	})

	logger.Info("worker started", "redis_cache", cfg.RedisURL != "",
		"session_cleanup_interval", cfg.SessionCleanupInterval.String(), "refunds", refunder != nil,
		"payment_expiry_grace", cfg.PaymentExpiryGrace.String())
	env.ReportReady("")
	<-ctx.Done()
	logger.Info("shutdown started, waiting for running jobs")
	wg.Wait()
	stopMetrics()
	logger.Info("worker stopped")
	return nil
}

// holdExpirer is what expireHolds needs of a checkout.Expirer (a fake in
// tests).
type holdExpirer interface {
	ExpireDue(ctx context.Context) (checkout.ExpiryResult, error)
	NextExpiry(ctx context.Context) (wait time.Duration, ok bool, err error)
}

// cacheWarmer is what the warm-cache job needs of a catalog.Warmer (a fake
// in tests).
type cacheWarmer interface {
	WarmUpcoming(ctx context.Context) (catalog.WarmResult, error)
}

// warmCache is one run of the warm-cache job: it refreshes the cache of
// the events opening soon, records what it did in m (nil: not recorded),
// an unfinished run's refreshes included, and logs a line when there was
// something to warm. Errors are returned for the runner to log.
func warmCache(ctx context.Context, warmer cacheWarmer, m *workerMetrics) error {
	result, err := warmer.WarmUpcoming(ctx)
	m.warmed(result.EventSales+result.Layouts, result.LayoutsFresh, result.Failed)
	if err != nil {
		return err
	}
	if result.Events > 0 {
		slog.InfoContext(ctx, "cache warmed", "job", "warm-cache",
			"events", result.Events, "event_sales", result.EventSales,
			"layouts", result.Layouts, "layouts_fresh", result.LayoutsFresh, "failed", result.Failed)
	}
	return nil
}

// expireHolds is one run of the hold-expiry job: expire every hold past
// its expiry, then return how long until the next one expires (RunScheduled
// keeps it within 1 s and 30 s; with no active hold, the 30 s). Logged as
// the session cleanup: one Info line when it expired something, even when
// the run then failed, so the count is never lost; errors are returned,
// and the runner logs them at ERROR. After a failure it retries in
// holdExpiryRetry.
//
// A backlog is not a failure (decided 2026-12-08): a run that reached its
// time limit (holdExpiryTimeout) after expiring holds, with none failed,
// was busy, not stuck, so it logs a Warn and the next run starts after
// ExpiryMinWait (1 s), not an ERROR and holdExpiryRetry. A run that
// reached it without expiring anything has a hung query, and one where a
// hold failed has a problem someone must see (decided 2026-12-08, after
// review): both are errors, as before, the latter's naming the first
// failure.
//
// Holds skipped because they are locked (the hold's row, NOWAIT, or its
// tickets past the lock timeout) are counted in the Info line, not an
// error (decided 2026-12-08, after review): a run that reached its time
// limit having only skipped holds is not hung either (a Warn, and
// holdExpirySkippedWait); a finished run whose only due holds were skipped
// waits holdExpirySkippedWait, not 1 s; a hold skipped ExpirySkipWarnAfter
// runs in a row is reported once, in a Warn naming it.
//
// m records the run's counts (nil: not recorded).
func expireHolds(ctx context.Context, expirer holdExpirer, m *workerMetrics) (time.Duration, error) {
	start := time.Now()
	result, err := expirer.ExpireDue(ctx)
	m.expired(result)
	if result.Expired > 0 || result.Skipped > 0 {
		slog.InfoContext(ctx, "expired holds", "job", "hold-expiry", "expired", result.Expired,
			"tickets", result.Tickets, "failed", result.Failed, "skipped", result.Skipped,
			"duration_ms", time.Since(start).Milliseconds(), "finished", err == nil)
	}
	if len(result.Stuck) > 0 {
		slog.WarnContext(ctx, "hold expiry keeps skipping holds another transaction keeps locked (the hold or its tickets)",
			"job", "hold-expiry", "hold_ids", result.Stuck, "runs_in_a_row", checkout.ExpirySkipWarnAfter)
	}
	onlySkipped := result.Expired == 0 && result.Failed == 0 && result.Skipped > 0
	if err != nil && result.Failed == 0 && (result.Expired > 0 || onlySkipped) &&
		errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if onlySkipped {
			slog.WarnContext(ctx, "hold expiry: the run reached its time limit skipping locked holds; the next run starts in 5 s",
				"job", "hold-expiry", "skipped", result.Skipped, "time_limit", holdExpiryTimeout.String())
			return holdExpirySkippedWait, nil
		}
		slog.WarnContext(ctx, "hold expiry backlog: the run reached its time limit with holds still due; the next run starts in 1 s",
			"job", "hold-expiry", "expired", result.Expired, "failed", result.Failed, "time_limit", holdExpiryTimeout.String())
		return checkout.ExpiryMinWait, nil
	}
	if err != nil {
		return holdExpiryRetry, err
	}
	if onlySkipped {
		return holdExpirySkippedWait, nil
	}
	wait, ok, err := expirer.NextExpiry(ctx)
	if err != nil {
		return holdExpiryRetry, err
	}
	if !ok {
		return checkout.ExpiryMaxWait, nil
	}
	return wait, nil
}

// refunder is what runRefunds needs of a checkout.Refunder (a fake in
// tests).
type refunder interface {
	RefundDue(ctx context.Context) (checkout.RefundResult, error)
	CheckOverdue(ctx context.Context) error
	NextRefund(ctx context.Context) (wait time.Duration, ok bool, err error)
}

// runRefunds is one run of the refunds job: try every refund due, then log
// the overdue ones (hourly at most), then return how long until the next
// one is due (RunScheduled keeps it within 1 s and 30 s; with none owed,
// the 30 s). One Info line when the run claimed anything, even when it
// then failed, so the counts are never lost; each refund's own outcome is
// logged by the refunder. A run whose claims failed (the database) or
// that was stopped returns the error (logged at ERROR by the runner, at
// Info for the shutdown) and retries in refundsRetry; so does a run
// stopped during the overdue check. A failing overdue check is logged (throttled through overdueFailures: one line per 10 s
// while the database is down, follow-up 2 of build step 5, item 4) and
// doesn't stop the refunds.
//
// m records the run's outcomes (nil: not recorded).
func runRefunds(ctx context.Context, r refunder, overdueFailures *logging.Throttled, m *workerMetrics) (time.Duration, error) {
	start := time.Now()
	result, err := r.RefundDue(ctx)
	m.refunded(result)
	if result.Any() {
		slog.InfoContext(ctx, "refunds tried", "job", "refunds", "refunded", result.Refunded,
			"waiting", result.Waiting, "unavailable", result.Unavailable, "unauthorized", result.Unauthorized, "given_up", result.GivenUp,
			"failed", result.Failed, "duration_ms", time.Since(start).Milliseconds(), "finished", err == nil)
	}
	if err != nil {
		return refundsRetry, err
	}
	if err := r.CheckOverdue(ctx); err != nil {
		if ctx.Err() != nil {
			// The run was stopped (the shutdown, or its deadline) during
			// the check: not a failing check. Returned like any stopped
			// run, for the runner to log (Info for the shutdown). Found by
			// the end-to-end tests (Phase 2 step 2c): a stop right as the
			// job started logged an ERROR.
			return refundsRetry, err
		}
		overdueFailures.Error(ctx, "refunds: checking for overdue refunds failed", "job", "refunds", "error", err)
	}
	wait, ok, err := r.NextRefund(ctx)
	if err != nil {
		return refundsRetry, err
	}
	if !ok {
		return refundsMaxWait, nil
	}
	return wait, nil
}

// expiredSessionDeleter is what cleanSessions needs of an
// auth.SessionCleaner (a fake in tests).
type expiredSessionDeleter interface {
	DeleteExpired(ctx context.Context) (auth.CleanupResult, error)
}

// cleanSessions is one run of the session-cleanup job. It logs one Info
// line when it deleted something (decided 2026-11-30, option 4A: nothing
// on a run with nothing to delete), even when the run then stopped or
// failed, so the count is never lost. Errors are returned, and RunEvery
// always logs them at ERROR (a run stopped by the shutdown, at Info: that
// is expected). Whether the job is alive at all is for a metric later, or
// RunEvery's own "job started" line, not for this one.
//
// job is the job's name and kind names the sessions in the log line
// ("sessions" or "organizer sessions"); m records the count (nil: not
// recorded).
func cleanSessions(ctx context.Context, job, kind string, cleaner expiredSessionDeleter, m *workerMetrics) error {
	start := time.Now()
	result, err := cleaner.DeleteExpired(ctx)
	m.deleted(job, result)
	if err != nil {
		err = fmt.Errorf("%s: %w", kind, err)
	}
	if result.Deleted > 0 {
		slog.InfoContext(ctx, "expired "+kind+" deleted", "job", job, "deleted", result.Deleted,
			"batches", result.Batches, "duration_ms", time.Since(start).Milliseconds(), "finished", err == nil)
	}
	return err
}
