// Command worker runs Ticketsmaster's background jobs (warm-cache,
// hold-expiry, refunds, session-cleanup, org-session-cleanup). The work is
// in internal/app/worker (Phase 2 step 2: the end-to-end tests start it
// too); main loads .env, turns the stop signals into a cancelled context and
// reports the error.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/app"
	"github.com/bigmohyy/ticketsmaster-clone/internal/app/worker"
)

func main() {
	// .env is optional: in production the real environment is used.
	_ = godotenv.Load()
	// Ctrl+C (SIGINT) or SIGTERM cancels ctx: the jobs' runs in progress are
	// cancelled and the worker exits once every job has returned. After the
	// first signal the default behaviour is back, so a second one kills at
	// once.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	err := worker.Run(ctx, app.Env{Getenv: os.Getenv, Stdout: os.Stdout, DefaultLogger: true})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
