// Command fakepay is a fake payment provider for development and tests
// (step 5; docs/api-design.md "Step 5 design" 5.5). The work is in
// internal/app/fakepay (Phase 2 step 2: the end-to-end tests start it too);
// main loads .env, turns the stop signals into a cancelled context and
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
	"github.com/bigmohyy/ticketsmaster-clone/internal/app/fakepay"
)

func main() {
	// .env is optional: in production the real environment is used.
	_ = godotenv.Load()
	// Ctrl+C (SIGINT) in a terminal, or SIGTERM from Docker and other
	// platforms, cancels ctx and starts the shutdown. After the first
	// signal the default behaviour is back, so a second one kills at once.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	err := fakepay.Run(ctx, app.Env{Getenv: os.Getenv, Stdout: os.Stdout, DefaultLogger: true})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
