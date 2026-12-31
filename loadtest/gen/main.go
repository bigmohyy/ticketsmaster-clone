// Command gen fills the load-test stack's empty database with the data the
// k6 scenarios use (docs/api-design.md 7.5, Phase 2 step 4b):
//
//   - a stadium of 50,000 seats (50 sections of 40 rows of 25 seats) and
//     two events on it, both on sale from now until they start in 30 days:
//     the big event, a ticket for every seat in four price tiers (buying
//     under load, browsing), and the rush, 300 tickets and high demand (the
//     on-sale rush);
//   - 10,000 fans (fan-000001@loadtest.invalid ...), one password for all,
//     each with a session made by the auth package's own code and signed
//     with the stack's SESSION_TOKEN_SECRET.
//
// It writes loadtest/out/fans.csv (user_id,email,cookie) and
// loadtest/out/manifest.json (the IDs, counts and password). Run it from the
// repository's root once the stack is up:
//
//	go run ./loadtest/gen
//
// It refuses any database but the stack's (Postgres started with
// ticketsmaster.purpose=loadtest) and one that already has data: generate
// once per fresh stack (down -v, then up).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/joho/godotenv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// settings are the flags.
type settings struct {
	env      map[string]string // the stack's settings (loadtest.env)
	dbURL    string            // the stack's Postgres, from this machine
	outDir   string
	password string
	sizes    sizes
}

// defaultPassword is every fan's password: load-test only, like the stack's
// other secrets.
const defaultPassword = "load test fan passphrase"

func main() {
	s := settings{sizes: defaultSizes}
	envFile := flag.String("env", "loadtest/loadtest.env", "the stack's settings, for SESSION_TOKEN_SECRET and the session lifetimes")
	flag.StringVar(&s.dbURL, "db", "postgres://loadtest:loadtest@127.0.0.1:5435/ticketing?sslmode=disable", "the stack's Postgres")
	flag.StringVar(&s.outDir, "out", "loadtest/out", "where to write fans.csv and manifest.json")
	flag.StringVar(&s.password, "password", defaultPassword, "every fan's password")
	flag.IntVar(&s.sizes.sections, "sections", defaultSizes.sections, "sections in the stadium")
	flag.IntVar(&s.sizes.rows, "rows", defaultSizes.rows, "rows per section")
	flag.IntVar(&s.sizes.seatsPerRow, "seats-per-row", defaultSizes.seatsPerRow, "seats per row")
	flag.IntVar(&s.sizes.rushTickets, "rush-tickets", defaultSizes.rushTickets, "tickets of the rush event")
	flag.IntVar(&s.sizes.fans, "fans", defaultSizes.fans, "fans, each with a session")
	flag.Parse()

	env, err := godotenv.Read(*envFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL: read the stack's settings:", err)
		os.Exit(1)
	}
	s.env = env

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, s, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
}

// run generates everything and writes the files, printing one line per
// phase with its time.
func run(ctx context.Context, s settings, out io.Writer) error {
	if err := s.sizes.validate(); err != nil {
		return err
	}
	if s.password == "" {
		return errors.New("-password must not be empty")
	}
	// The API's own reading of its settings, so the secret and the session
	// lifetimes are exactly what both API servers use.
	cfg, err := config.Load(func(key string) string {
		if key == "DATABASE_URL" {
			return s.dbURL
		}
		return s.env[key]
	})
	if err != nil {
		return fmt.Errorf("the stack's settings: %w", err)
	}
	if cfg.Auth.SessionTokenSecret == nil {
		return errors.New("the stack's settings have no SESSION_TOKEN_SECRET: the API servers would each make their own")
	}

	opts := database.DefaultOptions()
	opts.AppName = "ticketsmaster-loadgen"
	opts.MinConns = 0
	pool, err := database.NewPool(ctx, s.dbURL, opts)
	if err != nil {
		return fmt.Errorf("connect to the stack's Postgres: %w", err)
	}
	defer pool.Close()

	if err := checkThrowaway(ctx, pool); err != nil {
		return err
	}
	if err := clearOutput(s.outDir); err != nil {
		return fmt.Errorf("prepare %s: %w", s.outDir, err)
	}

	phase := time.Now()
	done := func(what string) {
		fmt.Fprintf(out, "ok   %s (%s)\n", what, time.Since(phase).Round(10*time.Millisecond))
		phase = time.Now()
	}
	started := phase

	c, err := writeCatalog(ctx, pool, s.sizes)
	if err != nil {
		return err
	}
	done(fmt.Sprintf("the stadium (%d seats) and two events (%d and %d tickets)", s.sizes.seats(), c.big.Tickets, c.rush.Tickets))

	fans, sample, err := writeFans(ctx, pool, s.sizes.fans, s.password,
		auth.SessionLifetime{Idle: cfg.Auth.SessionIdle, Absolute: cfg.Auth.SessionAbsolute}, cfg.Auth.SessionTokenSecret)
	if err != nil {
		return err
	}
	done(fmt.Sprintf("%d fans with a session each", len(fans)))

	// Fresh statistics, so the first queries under load are planned on the
	// real row counts rather than on an empty table's.
	if _, err := pool.Exec(ctx, "ANALYZE"); err != nil {
		return fmt.Errorf("analyze: %w", err)
	}
	if err := verify(ctx, pool, s.sizes, c); err != nil {
		return err
	}
	done("analyzed and checked")

	if err := writeOutput(s.outDir, newManifest(time.Now(), s.password, s.sizes, c, sample), fans); err != nil {
		return err
	}
	done("wrote " + s.outDir + "/" + fansFile + " and " + manifestFile)
	fmt.Fprintf(out, "generated in %s: big event %d, rush event %d\n",
		time.Since(started).Round(100*time.Millisecond), c.big.EventID, c.rush.EventID)
	return nil
}
