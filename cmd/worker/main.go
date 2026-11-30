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
//   - hold expiry: Phase 1, step 4.
package main

import (
	"context"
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

	if cfg.RedisURL == "" {
		logger.Warn("REDIS_URL not set: cache warming is off")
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

	// Expired sessions: Postgres only, so it runs with or without Redis.
	// Started last (found in review, 2026-11-30): a job starts its first run
	// at once, so a setup step failing after it (a bad REDIS_URL) would
	// return and close the pool under a running DELETE. Nothing after this
	// point can fail.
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
