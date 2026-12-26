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
	// Ready, if set, is called once the program is serving: with the
	// address it serves on, or "" for the worker, which listens on nothing.
	Ready func(addr string)
	// DefaultLogger makes the program's logger slog's default, which every
	// package logs through. main sets it; tests don't (three servers in one
	// process would replace each other's).
	DefaultLogger bool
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
