// Command worker runs Ticketsmaster's background jobs. It is a separate
// process from the API, so background work never slows down requests, and
// each job runs once however many API servers there are.
//
// Jobs:
//   - warm-cache: every minute, loads the seat maps (layout, sections and
//     sale setup) of events whose sale opens in the next 15 minutes into
//     Redis (needs REDIS_URL).
//   - session-cleanup: every SESSION_CLEANUP_INTERVAL (1h by default),
//     deletes expired sessions (Postgres only).
//   - hold-expiry: expires holds past their expiry and frees their
//     tickets, waking at the next expiry (at least 1 s, at most 30 s
//     apart); clears the freed sections' cached seat statuses when
//     REDIS_URL is set.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/buildinfo"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/cache"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/jobs"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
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
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	_ = godotenv.Load()

	// Only the worker's own settings: never the API's secrets.
	cfg, err := config.LoadWorker()
	if err != nil {
		return err
	}

	logger := logging.New(cfg.Env, cfg.LogLevel, os.Stdout).With(
		"service", "worker",
		"env", cfg.Env,
		"version", buildinfo.Version(),
	)
	slog.SetDefault(logger)

	// Cancelled on Ctrl+C or SIGTERM. A job's run in progress is cancelled
	// too (it is not allowed to finish; see jobs.RunEvery), and the worker
	// exits once every job has returned.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := database.NewPool(ctx, cfg.DatabaseURL, database.DefaultOptions())
	if err != nil {
		return err
	}
	defer func() {
		pool.Close()
		logger.Info("database pool closed")
	}()

	// Each job runs in its own goroutine; wg waits for all of them to return
	// (their cancelled run included) before the resources above are closed.
	var wg sync.WaitGroup

	// seatCache clears the cached seat statuses of the sections whose
	// holds expired: a nil interface without Redis (nothing to clear).
	var seatCache checkout.SeatCache
	if cfg.RedisURL == "" {
		logger.Warn("REDIS_URL not set: cache warming is off, and expired holds' seat caches won't be cleared")
	} else {
		redisCache, err := cache.NewRedis(cfg.RedisURL)
		if err != nil {
			return err
		}
		defer func() {
			_ = redisCache.Close()
			logger.Info("redis connections closed")
		}()

		// The same repository and cache keys as the API, so what the worker
		// writes is exactly what the API reads.
		repo := catalog.NewRepository(pool)
		warmer := catalog.NewWarmer(repo, catalog.NewCachedStore(repo, redisCache), time.Now, warmLead)
		seatCache = catalog.NewSectionTicketsForgetter(redisCache)

		wg.Go(func() {
			jobs.RunEvery(ctx, "warm-cache", warmInterval, func(ctx context.Context) error {
				result, err := warmer.WarmUpcoming(ctx)
				if err != nil {
					return err
				}
				if result.Events > 0 {
					slog.InfoContext(ctx, "cache warmed", "job", "warm-cache",
						"events", result.Events, "event_sales", result.EventSales,
						"layouts", result.Layouts, "layouts_fresh", result.LayoutsFresh, "failed", result.Failed)
				}
				return nil
			})
		})
	}

	// Expired holds and expired sessions: Postgres first, so they run with
	// or without Redis. Started last (found in review, 2026-11-30): a job
	// starts its first run at once, so a setup step failing after it (a bad
	// REDIS_URL) would return and close the pool under a running
	// transaction. Nothing after this point can fail.
	expirer := checkout.NewExpirer(checkout.NewRepository(pool), seatCache)
	wg.Go(func() {
		jobs.RunScheduled(ctx, "hold-expiry", jobs.Schedule{
			MinWait: checkout.ExpiryMinWait, MaxWait: checkout.ExpiryMaxWait, Timeout: holdExpiryTimeout,
		}, func(ctx context.Context) (time.Duration, error) {
			return expireHolds(ctx, expirer)
		})
	})

	cleaner := auth.NewSessionCleaner(auth.NewRepository(pool), time.Now)
	wg.Go(func() {
		jobs.RunEvery(ctx, "session-cleanup", cfg.SessionCleanupInterval, func(ctx context.Context) error {
			return cleanSessions(ctx, cleaner)
		})
	})

	logger.Info("worker started", "redis_cache", cfg.RedisURL != "",
		"session_cleanup_interval", cfg.SessionCleanupInterval.String())
	<-ctx.Done()
	stop() // a second Ctrl+C now kills the process at once
	logger.Info("shutdown started, waiting for running jobs")
	wg.Wait()
	logger.Info("worker stopped")
	return nil
}

// holdExpirer is what expireHolds needs of a checkout.Expirer (a fake in
// tests).
type holdExpirer interface {
	ExpireDue(ctx context.Context) (checkout.ExpiryResult, error)
	NextExpiry(ctx context.Context) (wait time.Duration, ok bool, err error)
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
func expireHolds(ctx context.Context, expirer holdExpirer) (time.Duration, error) {
	start := time.Now()
	result, err := expirer.ExpireDue(ctx)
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
func cleanSessions(ctx context.Context, cleaner expiredSessionDeleter) error {
	start := time.Now()
	result, err := cleaner.DeleteExpired(ctx)
	if result.Deleted > 0 {
		slog.InfoContext(ctx, "expired sessions deleted", "job", "session-cleanup", "deleted", result.Deleted,
			"batches", result.Batches, "duration_ms", time.Since(start).Milliseconds(), "finished", err == nil)
	}
	return err
}
