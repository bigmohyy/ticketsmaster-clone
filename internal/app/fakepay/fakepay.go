// Package fakepay runs the fake payment provider for development and tests
// (step 5; docs/api-design.md "Step 5 design" 5.5): checkout sessions our
// API creates, a JSON endpoint a "fan" completes them with, and signed
// webhooks to our API, sent from an outbox with retries. It plays a
// separate company: its own settings (FAKEPAY_*), secrets and schema.
// cmd/fakepay runs it; the end-to-end tests start it in their own process
// (Phase 2 step 2).
//
// Jobs, besides the HTTP server:
//   - deliver: every FAKEPAY_POLL_INTERVAL (sooner while a backlog lasts),
//     sends the due webhook events, each run long enough for a whole send
//     (fakepay.RunDelivery);
//   - expire-sessions: a second after each run ends, ends open sessions
//     past their expiry (payment.expired), in batches, each run up to a
//     minute (jobs.RunScheduled: a backlog isn't cut off after a second).
package fakepay

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/app"
	fp "github.com/bigmohyy/ticketsmaster-clone/internal/fakepay"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/buildinfo"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/jobs"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/metrics"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/tracing"
)

const (
	// expireInterval is the wait after an expiry run before the next.
	expireInterval = time.Second
	// expireRunTimeout bounds one expiry run (every batch due then).
	expireRunTimeout = time.Minute
	// shutdownTimeout bounds the wait for requests in flight on shutdown.
	shutdownTimeout = 10 * time.Second
)

// Run starts fakepay and serves until ctx is cancelled, then shuts down: the
// server first (requests in flight finish), then its jobs, then the pool. It
// returns nil after a clean stop.
func Run(ctx context.Context, env app.Env) error {
	if env.Listener != nil {
		defer func() { _ = env.Listener.Close() }() // closed already by Shutdown, unless setup failed
	}
	if env.MetricsListener != nil {
		defer func() { _ = env.MetricsListener.Close() }() // closed already by its server's stop, unless setup failed
	}
	if err := env.Check(); err != nil {
		return err
	}
	cfg, err := fp.LoadConfig(env.Getenv)
	if err != nil {
		return err
	}
	logger := logging.New(cfg.Env, cfg.LogLevel, env.Stdout).With(
		"service", "fakepay",
		"env", cfg.Env,
		"version", buildinfo.Version(),
	)
	env.UseLogger(logger)

	// Traces (step 3c): set up first, so its stop, deferred first, runs
	// last. Its jobs record no trace of their own (they poll every half
	// second); a webhook it sends starts one (a client span), which our
	// API's request links to.
	tp, stopTracing, err := env.Tracing(ctx, logger, cfg.Tracing, "fakepay", cfg.Env)
	if err != nil {
		return err
	}
	defer stopTracing()

	// The jobs get a context of their own, cancelled when Run returns: when
	// the server fails, they stop too.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	poolOptions := database.DefaultOptions()
	poolOptions.AppName = "ticketsmaster-fakepay" // pg_stat_activity tells the programs apart (F3)
	poolOptions.Tracer = tracing.NewDBTracer(tp)
	pool, err := database.NewPool(ctx, cfg.DatabaseURL, poolOptions)
	if err != nil {
		return err
	}
	defer func() {
		pool.Close()
		logger.Info("database pool closed")
	}()

	// The port first: an instance whose port is taken exits here, before
	// touching the endpoint or delivering anything.
	ln, err := env.Listen(cfg.Port)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }() // closed already by Shutdown, unless setup failed
	metricsLn, err := env.ListenMetrics(cfg.MetricsAddr, cfg.MetricsPort)
	if err != nil {
		return err
	}
	defer func() { _ = metricsLn.Close() }() // closed already by its server's stop, unless setup failed

	if err := fp.EnsureEndpoint(ctx, pool, fp.EndpointID, cfg.WebhookURL, cfg.WebhookSecret); err != nil {
		return err
	}
	service := fp.NewService(pool, fp.EndpointID, cfg.PublicURL, cfg.Delivery.RetryWindow)
	deliverer := fp.NewDeliverer(pool, fp.EndpointID, cfg.Delivery).WithTransport(tracing.Transport(tp, "webhook", nil))

	// Its metrics (Phase 2 step 3): the requests it answers, by route, on
	// its own port, so a load test sees the provider's side too. Its spans
	// (3c) are the router's: the API-key routes continue our API's trace,
	// so a payment's call and fakepay's work are one trace; the routes a
	// fan's browser calls start their own.
	registry := metrics.NewRegistry()
	metrics.RegisterPool(registry, pool)
	srv := &http.Server{
		Handler:           metrics.NewHTTP(registry).Middleware(fp.NewRouter(service, cfg.APIKey, pool, tp)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	// The jobs start once nothing above can fail any more, so a failed
	// setup never closes the pool under a running job.
	var wg sync.WaitGroup
	wg.Go(func() { fp.RunDelivery(ctx, deliverer, cfg.PollInterval) })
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

	logger.Info("fakepay starting", "addr", ln.Addr().String(), "public_url", cfg.PublicURL,
		// The webhook URL, not its secret; the secrets only as configured.
		"webhook_url", cfg.WebhookURL, "endpoint_id", fp.EndpointID,
		"poll_interval", cfg.PollInterval.String(), "retry_window", cfg.Delivery.RetryWindow.String(),
		"retry_base", cfg.Delivery.RetryBase.String(), "retry_max", cfg.Delivery.RetryMax.String(),
		"delivery_timeout", cfg.Delivery.Timeout.String(), "disable_after", cfg.Delivery.DisableAfter.String())
	stopMetrics := app.StartMetrics(logger, metricsLn, metrics.Handler(registry))
	runErr := app.Serve(ctx, logger, srv, ln, shutdownTimeout, env.ReportReady)
	cancel() // the jobs stop, whether the server stopped or failed
	wg.Wait()
	stopMetrics()
	logger.Info("fakepay stopped")
	return runErr
}
