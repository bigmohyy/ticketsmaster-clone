// Command api runs the Ticketsmaster HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/joho/godotenv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
	"github.com/bigmohyy/ticketsmaster-clone/internal/server"
)

// main only reports failure. All the work happens in run, which returns an
// error instead of exiting, so deferred cleanup (like closing the database
// pool) always runs.
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	// Load .env if it exists. In production there is no .env file and the
	// real environment variables are used, so a missing file is not an error.
	_ = godotenv.Load()

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// Every package logs through slog's default logger, so it is set once here.
	logger := logging.New(cfg.Env, os.Stdout)
	slog.SetDefault(logger)

	ctx := context.Background()

	pool, err := database.NewPool(ctx, cfg.DatabaseURL, database.DefaultOptions())
	if err != nil {
		return err
	}
	defer pool.Close()

	srv := &http.Server{
		Addr:    cfg.Addr(),
		Handler: server.New(server.Deps{DB: pool}),

		// Go's server has no timeouts by default. Without them, slow or
		// malicious clients can hold connections open indefinitely.
		ReadHeaderTimeout: 5 * time.Second,  // sending the request headers
		ReadTimeout:       10 * time.Second, // reading the whole request
		WriteTimeout:      15 * time.Second, // writing the response
		IdleTimeout:       60 * time.Second, // keeping an unused connection open

		// The server's own internal errors go through our logger too.
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	logger.Info("server starting", "addr", srv.Addr, "env", cfg.Env)

	// ListenAndServe blocks until the server stops. ErrServerClosed means it
	// was shut down on purpose, which is not a failure.
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	return nil
}
