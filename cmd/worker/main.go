// Command worker runs Ticketsmaster's background jobs. It is a separate
// process from the API, so background work never slows down requests, and
// each job runs once however many API servers there are.
//
// Jobs:
//   - warm-cache: every minute, loads the seat maps (layout, sections and
//     sale setup) of events whose sale opens in the next 15 minutes into
//     Redis (needs REDIS_URL).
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
					slog.InfoContext(ctx, "cache warmed",
						"events", result.Events, "event_sales", result.EventSales,
						"layouts", result.Layouts, "layouts_fresh", result.LayoutsFresh, "failed", result.Failed)
				}
				return nil
			})
		})
	}

	logger.Info("worker started", "redis_cache", cfg.RedisURL != "")
	<-ctx.Done()
	stop() // a second Ctrl+C now kills the process at once
	logger.Info("shutdown started, waiting for running jobs")
	wg.Wait()
	logger.Info("worker stopped")
	return nil
}
