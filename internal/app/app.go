// Package app holds what the three programs (the API, the worker and fakepay)
// share as runnable units (docs/api-design.md, "Phase 2 design", step 2, E1):
// each lives in a package of its own under internal/app with a Run function,
// so a test can start them in its own process (the end-to-end tests), and
// each cmd/*/main.go only loads .env, catches the stop signals and reports
// the error.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/trace"
)

// Env is what Run gets from its caller instead of reading the process's
// own state: main passes os.Getenv and os.Stdout; a test passes a map of
// settings and a writer of its own, so several servers can run in one
// process side by side (E2).
type Env struct {
	// Getenv returns a setting, "" when unset. Required.
	Getenv func(string) string
	// Stdout receives the program's log lines. Required.
	Stdout io.Writer
	// Listener, if set, is the socket a server serves on instead of
	// listening on its configured port. A test opens one on a free port
	// (127.0.0.1:0) for each server before starting any (E3), so it knows
	// every address up front: fakepay's webhook URL points to the API and
	// the API's provider URL to fakepay. Run closes it.
	Listener net.Listener
	// MetricsListener, if set, is the socket the program's metrics server
	// (/metrics, step 3) serves on instead of its configured metrics port;
	// a test opens it like Listener. Run closes it.
	MetricsListener net.Listener
	// Ready, if set, is called once the program is serving: with the
	// address it serves on, or "" for the worker, which serves only its
	// metrics.
	Ready func(addr string)
	// DefaultLogger makes the program's logger slog's default, which every
	// package logs through. main sets it; tests don't (three servers in one
	// process would replace each other's).
	DefaultLogger bool
	// TracerProvider, if set, is the provider the program records its spans
	// through instead of one built from its settings (step 3c): a test
	// passes one recording in memory, one per program. Run never shuts it
	// down.
	TracerProvider trace.TracerProvider
}

// Check reports what is missing in env, so a caller's mistake is an error
// rather than a panic halfway through starting.
func (env Env) Check() error {
	var errs []error
	if env.Getenv == nil {
		errs = append(errs, errors.New("app.Env.Getenv is required"))
	}
	if env.Stdout == nil {
		errs = append(errs, errors.New("app.Env.Stdout is required"))
	}
	return errors.Join(errs...)
}

// Listen returns env.Listener when set, otherwise a new listener on port.
func (env Env) Listen(port string) (net.Listener, error) {
	if env.Listener != nil {
		return env.Listener, nil
	}
	ln, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	return ln, nil
}

// ListenMetrics returns env.MetricsListener when set, otherwise a new
// listener on port, for the metrics server.
//
// It listens on every interface, like the public port: a decision of step
// 3 (7.3), so a Prometheus in Docker can reach it; METRICS_ADDR, to choose
// the interface, is checked in build step 3d (open-items).
func (env Env) ListenMetrics(port string) (net.Listener, error) {
	return env.listenMetricsOn("", port)
}

// listenMetricsOn is ListenMetrics on one host ("" for every interface);
// tests pass 127.0.0.1, which needs no firewall permission.
func (env Env) listenMetricsOn(host, port string) (net.Listener, error) {
	if env.MetricsListener != nil {
		return env.MetricsListener, nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, fmt.Errorf("listen for metrics: %w", err)
	}
	return ln, nil
}

// UseLogger makes logger slog's default when env asks for it.
func (env Env) UseLogger(logger *slog.Logger) {
	if env.DefaultLogger {
		slog.SetDefault(logger)
	}
}

// ReportReady calls env.Ready, if set, with addr.
func (env Env) ReportReady(addr string) {
	if env.Ready != nil {
		env.Ready(addr)
	}
}

// Serve runs srv on ln until ctx is cancelled or the server fails, then
// shuts it down: it stops accepting connections, closes idle ones and lets
// requests in flight finish for up to shutdownTimeout, then cuts off the
// rest. ready is called once the listener is accepting. It returns nil
// after a clean stop.
func Serve(ctx context.Context, logger *slog.Logger, srv *http.Server, ln net.Listener, shutdownTimeout time.Duration, ready func(addr string)) error {
	// The server runs in its own goroutine so Serve can wait for either a
	// stop or a server failure, whichever comes first. The channel has room
	// for one error, so the goroutine can always send and exit, even if no
	// one is receiving any more.
	serverErr := make(chan error, 1)
	go func() {
		// ErrServerClosed means Shutdown was called, which is not a failure.
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
		close(serverErr)
	}()
	// The listener is already accepting (net.Listen returned): connections
	// made from here on wait in its queue until Serve picks them up.
	if ready != nil {
		ready(ln.Addr().String())
	}

	select {
	case err := <-serverErr:
		// The server failed on its own.
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
		logger.Info("shutdown started", "timeout", shutdownTimeout.String())
	}

	// ctx is already cancelled, so the deadline needs a fresh context.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		// The deadline passed with requests still running: cut them off.
		_ = srv.Close()
		return fmt.Errorf("shutdown: requests still running after %s: %w", shutdownTimeout, err)
	}
	logger.Info("server stopped")
	return nil
}

// metricsShutdownTimeout bounds the metrics server's stop: a scrape takes
// milliseconds.
const metricsShutdownTimeout = 2 * time.Second

// StartMetrics serves handler (the program's /metrics) on ln in the
// background, on a server of its own: never the public API's router (step
// 3, M2 A), so no rate limit, Origin check or session is in the way, and
// the port can stay closed to the internet. It returns stop, which shuts
// the server down; programs call it after their main work has stopped, so
// a scrape during the shutdown still answers. A server failure is logged
// at ERROR: the program keeps running without its metrics.
func StartMetrics(logger *slog.Logger, ln net.Listener, handler http.Handler) (stop func()) {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", handler)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics server failed; the program goes on without /metrics", "error", err)
		}
	}()
	logger.Info("metrics server starting", "addr", ln.Addr().String())
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), metricsShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
		<-done
	}
}
