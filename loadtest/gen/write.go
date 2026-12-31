package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// purposeSetting is the Postgres setting only the load-test stack's
// database has (G2 A): lt-db starts with -c ticketsmaster.purpose=loadtest.
const (
	purposeSetting = "ticketsmaster.purpose"
	purposeValue   = "loadtest"
)

// errNotThrowaway means the database isn't one the generator may write to.
var errNotThrowaway = errors.New("not the load-test database")

// checkThrowaway refuses any database but the load-test stack's (K4, G2 A),
// one without the schema, and one that already has data (G6 A: one
// generation per fresh stack). It guards against mistakes, such as the dev
// database's URL: anyone who sets the setting on purpose gets through.
func checkThrowaway(ctx context.Context, pool *pgxpool.Pool) error {
	var purpose *string
	if err := pool.QueryRow(ctx, "SELECT current_setting($1, true)", purposeSetting).Scan(&purpose); err != nil {
		return fmt.Errorf("read %s: %w", purposeSetting, err)
	}
	if purpose == nil || *purpose != purposeValue {
		got := "unset"
		if purpose != nil {
			got = fmt.Sprintf("%q", *purpose)
		}
		return fmt.Errorf("%w: %s is %s, want %q (only loadtest/compose.yaml's lt-db has it); refusing to write",
			errNotThrowaway, purposeSetting, got, purposeValue)
	}
	var migrated bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('public.events') IS NOT NULL AND to_regclass('public.sessions') IS NOT NULL").Scan(&migrated); err != nil {
		return fmt.Errorf("look for the schema: %w", err)
	}
	if !migrated {
		return errors.New("the database has no schema: the stack's migrations haven't run")
	}
	var hasData bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM events) OR EXISTS (SELECT 1 FROM users)").Scan(&hasData); err != nil {
		return fmt.Errorf("look for data: %w", err)
	}
	if hasData {
		return errors.New("the database already has events or users: wipe the stack and start it again " +
			"(docker compose -f loadtest/compose.yaml down -v, then up)")
	}
	return nil
}

// catalog is what writeCatalog created, for the manifest.
type catalog struct {
	layoutID   int64
	sectionIDs []int64 // in creation order: section 1 first
	big, rush  eventInfo
}

// eventInfo is one generated event.
type eventInfo struct {
	EventID     int64         `json:"event_id"`
	Name        string        `json:"name"`
	TicketLimit int           `json:"ticket_limit"`
	HighDemand  bool          `json:"high_demand"`
	StartsAt    time.Time     `json:"starts_at"`
	SaleOpensAt time.Time     `json:"sale_opens_at"` // every release's one window, until StartsAt
	Tickets     int           `json:"tickets"`
	Releases    []releaseInfo `json:"releases"`
}

// releaseInfo is one release of a generated event.
type releaseInfo struct {
	ReleaseID    int64  `json:"release_id"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	PriceCents   int64  `json:"price_cents"`
	FirstSection int    `json:"first_section"` // 1-based, inclusive
	LastSection  int    `json:"last_section"`
	Tickets      int    `json:"tickets"`
}

// The generated events' shape (G4 A).
const (
	bigEventName      = "Load Test: The Big Show"
	bigTicketLimit    = 8
	rushEventName     = "Load Test: The Rush"
	rushTicketLimit   = 4
	rushReleaseName   = "Rush"
	rushPriceCents    = 12_000
	eventStartsInDays = 30
	eventLength       = 4 * time.Hour
)

// writeCatalog creates, in one transaction, the organizer, the place, the
// stadium's layout and both events with their releases, windows and
// tickets. Both sell until the events start. The rush event's sale opened a
// minute ago, and it is high demand, so its holds are rush holds. The big
// event's opened a day ago, past the API's HOLD_RUSH_PERIOD (1 h by
// default, at most 24 h), so it isn't in a rush period after a generation:
// steady buying, ordinary holds.
func writeCatalog(ctx context.Context, pool *pgxpool.Pool, sz sizes) (catalog, error) {
	var c catalog
	err := database.WithTx(ctx, pool, func(tx pgx.Tx) error {
		var orgID, cityID, venueID, subcategoryID int64
		var startsAt, bigOpensAt, rushOpensAt time.Time
		one := func(what, sql string, args []any, dest ...any) error {
			if err := tx.QueryRow(ctx, sql, args...).Scan(dest...); err != nil {
				return fmt.Errorf("create the %s: %w", what, err)
			}
			return nil
		}
		if err := one("organization", "INSERT INTO organizations (org_name) VALUES ('Load Test Promotions') RETURNING org_id",
			nil, &orgID); err != nil {
			return err
		}
		if err := one("city", "INSERT INTO cities (city_name, country) VALUES ('Loadtown', 'United States') RETURNING city_id",
			nil, &cityID); err != nil {
			return err
		}
		if err := one("venue", "INSERT INTO venues (venue_name, city_id) VALUES ('Load Test Stadium', $1) RETURNING venue_id",
			[]any{cityID}, &venueID); err != nil {
			return err
		}
		if err := one("subcategory", `WITH c AS (INSERT INTO categories (category_name) VALUES ('Load Tests') RETURNING category_id)
			INSERT INTO subcategories (category_id, subcategory_name) SELECT category_id, 'Stadium Shows' FROM c RETURNING subcategory_id`,
			nil, &subcategoryID); err != nil {
			return err
		}
		if err := one("layout", `INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
			VALUES ($1, $2, 'Stadium', 'layouts/loadtest/stadium.png') RETURNING layout_id`,
			[]any{orgID, venueID}, &c.layoutID); err != nil {
			return err
		}
		// The events start on the hour, by Postgres's clock.
		if err := one("times", `SELECT date_trunc('hour', now()) + make_interval(days => $1),
			now() - interval '1 day 1 minute', now() - interval '1 minute'`,
			[]any{eventStartsInDays}, &startsAt, &bigOpensAt, &rushOpensAt); err != nil {
			return err
		}

		// Sections "Section 001"...; rows "1"...; seats "1"... Ratings fall
		// from 5 in the front rows to 1 at the back.
		rows, err := tx.Query(ctx, `INSERT INTO sections (layout_id, section_name)
			SELECT $1, 'Section ' || lpad(n::text, 3, '0') FROM generate_series(1, $2::int) AS n ORDER BY n
			RETURNING section_id`, c.layoutID, sz.sections)
		if err != nil {
			return fmt.Errorf("create the sections: %w", err)
		}
		if c.sectionIDs, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
			return fmt.Errorf("create the sections: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO seats (section_id, row_label, seat_number, seat_rating)
			SELECT s.section_id, r::text, n::text, greatest(1, 5 - ((r - 1) * 5 / $2::int))
			FROM sections s
			CROSS JOIN generate_series(1, $2::int) AS r
			CROSS JOIN generate_series(1, $3::int) AS n
			WHERE s.layout_id = $1
			ORDER BY s.section_id, r, n`, c.layoutID, sz.rows, sz.seatsPerRow); err != nil {
			return fmt.Errorf("create the seats: %w", err)
		}

		c.big = eventInfo{Name: bigEventName, TicketLimit: bigTicketLimit, StartsAt: startsAt, SaleOpensAt: bigOpensAt}
		c.rush = eventInfo{Name: rushEventName, TicketLimit: rushTicketLimit, HighDemand: true, StartsAt: startsAt, SaleOpensAt: rushOpensAt}
		for _, e := range []*eventInfo{&c.big, &c.rush} {
			if err := tx.QueryRow(ctx, `INSERT INTO events (org_id, venue_id, layout_id, subcategory_id,
				event_name, event_status, ticket_limit, starts_at, ends_at, high_demand)
				VALUES ($1, $2, $3, $4, $5, 'published', $6, $7, $8, $9) RETURNING event_id`,
				orgID, venueID, c.layoutID, subcategoryID, e.Name, e.TicketLimit, startsAt, startsAt.Add(eventLength), e.HighDemand,
			).Scan(&e.EventID); err != nil {
				return fmt.Errorf("create the event %q: %w", e.Name, err)
			}
		}

		// The big event: every seat, one release per tier of sections.
		for _, t := range planTiers(sz.sections) {
			r := releaseInfo{Name: t.name, Type: t.releaseType, PriceCents: t.priceCents,
				FirstSection: t.firstSection, LastSection: t.lastSection}
			if err := createRelease(ctx, tx, c.big.EventID, &r, bigOpensAt, startsAt); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `INSERT INTO tickets (event_id, seat_id, release_id)
				SELECT $1, st.seat_id, $2
				FROM seats st
				JOIN sections s ON s.section_id = st.section_id
				WHERE s.section_id = ANY($3::bigint[])
				ORDER BY st.seat_id`, c.big.EventID, r.ReleaseID, c.sectionIDs[t.firstSection-1:t.lastSection])
			if err != nil {
				return fmt.Errorf("create the tickets of %q: %w", t.name, err)
			}
			r.Tickets = int(tag.RowsAffected())
			c.big.Tickets += r.Tickets
			c.big.Releases = append(c.big.Releases, r)
		}

		// The rush: only the first rushTickets seats get a ticket.
		r := releaseInfo{Name: rushReleaseName, Type: "standard", PriceCents: rushPriceCents, FirstSection: 1}
		if err := createRelease(ctx, tx, c.rush.EventID, &r, rushOpensAt, startsAt); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO tickets (event_id, seat_id, release_id)
			SELECT $1, st.seat_id, $2
			FROM seats st JOIN sections s ON s.section_id = st.section_id
			WHERE s.layout_id = $3
			ORDER BY st.seat_id
			LIMIT $4`, c.rush.EventID, r.ReleaseID, c.layoutID, sz.rushTickets)
		if err != nil {
			return fmt.Errorf("create the rush tickets: %w", err)
		}
		r.Tickets = int(tag.RowsAffected())
		// Seats were created section by section, so the rush's seats fill
		// the first sections in order.
		r.LastSection = (sz.rushTickets + sz.rows*sz.seatsPerRow - 1) / (sz.rows * sz.seatsPerRow)
		c.rush.Tickets = r.Tickets
		c.rush.Releases = []releaseInfo{r}
		return nil
	})
	return c, err
}

// createRelease creates a standard-sale release of eventID and its one
// public window, from opensAt to closesAt, and sets r.ReleaseID.
func createRelease(ctx context.Context, tx pgx.Tx, eventID int64, r *releaseInfo, opensAt, closesAt time.Time) error {
	if err := tx.QueryRow(ctx, `INSERT INTO releases (event_id, release_name, release_type, price)
		VALUES ($1, $2, $3, $4::bigint / 100.0) RETURNING release_id`,
		eventID, r.Name, r.Type, r.PriceCents).Scan(&r.ReleaseID); err != nil {
		return fmt.Errorf("create the release %q: %w", r.Name, err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at)
		VALUES ($1, $2, $3, $4)`, r.ReleaseID, eventID, opensAt, closesAt); err != nil {
		return fmt.Errorf("open the release %q: %w", r.Name, err)
	}
	return nil
}
