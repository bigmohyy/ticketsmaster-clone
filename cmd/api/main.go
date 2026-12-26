// Command api runs the Ticketsmaster HTTP API. The work is in
// internal/app/api (Phase 2 step 2: the end-to-end tests start it too); main
// loads .env, turns the stop signals into a cancelled context and reports
// the error.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/app"
	"github.com/bigmohyy/ticketsmaster-clone/internal/app/api"
)

func main() {
	// .env is optional: in production there is no file and the real
	// environment variables are used.
	_ = godotenv.Load()
	// Ctrl+C (SIGINT) in a terminal, or SIGTERM from Docker and other
	// platforms, cancels ctx and starts the shutdown. After the first
	// signal the default behaviour is back, so a second one kills at once.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	// Run returns an error instead of exiting, so its deferred cleanup (the
	// database pool, the Redis clients) always runs before os.Exit.
	err := api.Run(ctx, app.Env{Getenv: os.Getenv, Stdout: os.Stdout, DefaultLogger: true})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
