// Command orgadmin creates organizations and gives them owners (step 6,
// D3 A: there is no public organizer signup; ticketing platforms vet
// organizers first). The owner must already have an account (they sign up
// as a fan first): members are users (M1).
//
//	go run ./cmd/orgadmin create -name "Live Nation" -owner owner@example.com
//	go run ./cmd/orgadmin add-owner -org 1 -owner owner@example.com
//
// It reads DATABASE_URL (from the environment or .env), and never prints it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/organizer"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

const usage = `usage:
  orgadmin create -name NAME -owner EMAIL     create an organization with its first owner
  orgadmin add-owner -org ORG_ID -owner EMAIL make an existing account an owner of an organization`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "the organization's name")
	owner := fs.String("owner", "", "the owner's account email")
	orgID := fs.Int64("org", 0, "the organization's ID")
	if err := fs.Parse(rest); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q\n%s", fs.Arg(0), usage)
	}
	// Every argument is checked before connecting: a typo never waits for
	// the database.
	switch cmd {
	case "create":
		if strings.TrimSpace(*name) == "" {
			return fmt.Errorf("-name is required\n%s", usage)
		}
	case "add-owner":
		if *orgID <= 0 {
			return fmt.Errorf("-org is required (a positive organization ID)\n%s", usage)
		}
	default:
		return fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
	if strings.TrimSpace(*owner) == "" {
		return fmt.Errorf("-owner is required\n%s", usage)
	}

	_ = godotenv.Load()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return errors.New("DATABASE_URL is not set")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := database.NewPool(ctx, url, database.DefaultOptions())
	if err != nil {
		return fmt.Errorf("connect to the database: %w", err)
	}
	defer pool.Close()
	repo := organizer.NewRepository(pool)

	if cmd == "create" {
		id, err := organizer.CreateOrganization(ctx, repo, *name, *owner)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "created organization %d (%s) with owner %s\n", id, strings.TrimSpace(*name), *owner)
		return nil
	}
	_, changed, err := organizer.NewMembers(repo, noCache{}).MakeOwner(ctx, *orgID, *owner)
	if err != nil {
		return err
	}
	if !changed {
		fmt.Fprintf(out, "%s was already an owner of organization %d\n", *owner, *orgID)
		return nil
	}
	fmt.Fprintf(out, "%s is now an owner of organization %d\n", *owner, *orgID)
	return nil
}

// noCache is the SessionMarker of a tool without the Redis cache. A
// promoted member's organizer sessions are deleted in Postgres; a copy the
// API had cached lives at most the cache's 5 minutes, with the old (lower)
// role, so it grants nothing the member didn't have.
type noCache struct{}

func (noCache) MarkDeleted(context.Context, [][]byte) {}
