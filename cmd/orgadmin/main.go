// Command orgadmin creates organizations, gives them owners and creates
// teams (step 6, D3 A: there is no public organizer signup; ticketing
// platforms vet organizers first). The owner must already have an account
// (they sign up as a fan first): members are users (M1).
//
//	go run ./cmd/orgadmin create -name "Live Nation" -owner owner@example.com
//	go run ./cmd/orgadmin add-owner -org 1 -owner owner@example.com
//	go run ./cmd/orgadmin create-team -name "New York Giants" -subcategory 5 -venue 1
//
// Teams are created here too (6.9 G6): organizers pick them for matches.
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
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/bigmohyy/ticketsmaster-clone/internal/organizer"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

const usage = `usage:
  orgadmin create -name NAME -owner EMAIL     create an organization with its first owner
  orgadmin add-owner -org ORG_ID -owner EMAIL make an existing account an owner of an organization
  orgadmin create-team -name NAME -subcategory SUBCATEGORY_ID -venue VENUE_ID
                                              create a team (the venue is its home venue)`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// commandFlags are the flags each command uses; any other flag is refused,
// so a mistyped command line never silently ignores part of itself.
var commandFlags = map[string][]string{
	"create":      {"name", "owner"},
	"add-owner":   {"org", "owner"},
	"create-team": {"name", "subcategory", "venue"},
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "the organization's or team's name")
	owner := fs.String("owner", "", "the owner's account email")
	orgID := fs.Int64("org", 0, "the organization's ID")
	subcategoryID := fs.Int64("subcategory", 0, "the team's subcategory ID")
	venueID := fs.Int64("venue", 0, "the team's home venue ID")
	if err := fs.Parse(rest); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q\n%s", fs.Arg(0), usage)
	}
	if allowed, ok := commandFlags[cmd]; ok {
		var unused []string
		fs.Visit(func(f *flag.Flag) {
			if !slices.Contains(allowed, f.Name) {
				unused = append(unused, "-"+f.Name)
			}
		})
		if len(unused) > 0 {
			return fmt.Errorf("%s doesn't use %s\n%s", cmd, strings.Join(unused, ", "), usage)
		}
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
	case "create-team":
		if strings.TrimSpace(*name) == "" {
			return fmt.Errorf("-name is required\n%s", usage)
		}
		if *subcategoryID <= 0 || *venueID <= 0 {
			return fmt.Errorf("-subcategory and -venue are required (positive IDs)\n%s", usage)
		}
	default:
		return fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
	if cmd != "create-team" && strings.TrimSpace(*owner) == "" {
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

	if cmd == "create-team" {
		id, err := organizer.CreateTeam(ctx, repo, *name, *subcategoryID, *venueID)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "created team %d (%s)\n", id, strings.TrimSpace(*name))
		return nil
	}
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
