// Command fakepay is a fake payment provider for development and tests
// (step 5; docs/api-design.md "Step 5 design" 5.5): checkout sessions our
// API creates, a JSON endpoint a "fan" completes them with, and signed
// webhooks to our API, sent from an outbox with retries. It plays a
// separate company: its own settings (FAKEPAY_*), secrets and schema.
//
// Jobs, besides the HTTP server:
//   - deliver: every FAKEPAY_POLL_INTERVAL (sooner while a backlog lasts),
//     sends the due webhook events, each run long enough for a whole send
//     (fakepay.RunDelivery);
//   - expire-sessions: a second after each run ends, ends open sessions
//     past their expiry (payment.expired), in batches, each run up to a
//     minute (jobs.RunScheduled: a backlog isn't cut off after a second).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/fakepay"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/buildinfo"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/jobs"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

const (
	// expireInterval is the wait after an expiry run before the next.
	expireInterval = time.Second
	// expireRunTimeout bounds one expiry run (every batch due then).
	expireRunTimeout = time.Minute
	// shutdownTimeout bounds the wait for requests in flight on shutdown.
	shutdownTimeout = 10 * time.Second
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	_ = godotenv.Load()
	cfg, err := fakepay.LoadConfig(os.Getenv)
	if err != nil {
		return err
	}
	logger := logging.New(cfg.Env, cfg.LogLevel, os.Stdout).With(
		"service", "fakepay",
		"env", cfg.Env,
		"version", buildinfo.Version(),
	)
	slog.SetDefault(logger)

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

	// The port first: an instance whose port is taken exits here, before
	// touching the endpoint or delivering anything.
	ln, err := net.Listen("tcp", ":"+cfg.Port)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer func() { _ = ln.Close() }() // closed already by Shutdown, unless setup failed

	if err := fakepay.EnsureEndpoint(ctx, pool, fakepay.EndpointID, cfg.WebhookURL, cfg.WebhookSecret); err != nil {
		return err
	}
	service := fakepay.NewService(pool, fakepay.EndpointID, cfg.PublicURL, cfg.Delivery.RetryWindow)
	deliverer := fakepay.NewDeliverer(pool, fakepay.EndpointID, cfg.Delivery)

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           fakepay.NewRouter(service, cfg.APIKey, pool),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	// The jobs start once nothing above can fail any more, so a failed
	// setup never closes the pool under a running job.
	var wg sync.WaitGroup
	wg.Go(func() { fakepay.RunDelivery(ctx, deliverer, cfg.PollInterval) })
	wg.Go(func() {
		schedule := jobs.Schedule{MinWait: expireInterval, MaxWait: expireInterval, Timeout: expireRunTimeout}
		jobs.RunScheduled(ctx, "expire-sessions", schedule, func(ctx context.Context) (time.Duration, error) {
			n, err := service.ExpireDue(ctx)
			if n > 0 {
				slog.InfoContext(ctx, "sessions expired", "job", "expire-sessions", "expired", n)
			}
			return expireInterval, err
		})
	})

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("fakepay starting", "addr", srv.Addr, "public_url", cfg.PublicURL,
			// The webhook URL, not its secret; the secrets only as configured.
			"webhook_url", cfg.WebhookURL, "endpoint_id", fakepay.EndpointID,
			"poll_interval", cfg.PollInterval.String(), "retry_window", cfg.Delivery.RetryWindow.String(),
			"retry_base", cfg.Delivery.RetryBase.String(), "retry_max", cfg.Delivery.RetryMax.String(),
			"delivery_timeout", cfg.Delivery.Timeout.String(), "disable_after", cfg.Delivery.DisableAfter.String())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
		close(serverErr)
	}()

	var runErr error
	select {
	case err := <-serverErr:
		runErr = fmt.Errorf("http server: %w", err)
		stop() // the jobs stop too
	case <-ctx.Done():
		stop()
		logger.Info("shutdown started", "timeout", shutdownTimeout.String())
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
		runErr = errors.Join(runErr, fmt.Errorf("shutdown: %w", err))
	}
	wg.Wait()
	logger.Info("fakepay stopped")
	return runErr
}
