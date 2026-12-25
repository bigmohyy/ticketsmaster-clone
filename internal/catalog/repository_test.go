package catalog_test

// These tests run the repository's real SQL against Postgres. They are
// skipped unless DATABASE_URL is set, e.g. in PowerShell:
//
//	$env:DATABASE_URL="postgres://mohy:dev@localhost:5433/ticketing?sslmode=disable"
//	go test ./internal/catalog/ -v
//
// Each test works inside a transaction that is rolled back at the end, so it
// creates its own data, never sees half of someone else's, and leaves the
// database (including the seed data) exactly as it was.

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// testTx opens a transaction on the test database and rolls it back when the
// test ends.
func testTx(t *testing.T) pgx.Tx {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	ctx := context.Background()
	pool, err := database.NewPool(ctx, url, database.DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// fixture creates one event with: two performers, one match, a release at
// $129.50 with 2 available tickets and 1 held, a VIP release with a presale
// window, and a release with no tickets at all.
const fixture = `
INSERT INTO organizations (org_name) VALUES ('Repo Test Org');
INSERT INTO cities (city_name, country) VALUES ('Repo Test City', 'Testland');
INSERT INTO venues (venue_name, city_id)
  SELECT 'Repo Test Venue', city_id FROM cities WHERE city_name = 'Repo Test City';
INSERT INTO categories (category_name) VALUES ('Repo Test Category');
INSERT INTO subcategories (category_id, subcategory_name)
  SELECT category_id, 'Repo Test Sub' FROM categories WHERE category_name = 'Repo Test Category';
INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
  SELECT (SELECT org_id FROM organizations WHERE org_name = 'Repo Test Org'), venue_id, 'Repo Test Layout', 'x.png' FROM venues WHERE venue_name = 'Repo Test Venue';
INSERT INTO sections (layout_id, section_name)
  SELECT layout_id, 'S' FROM layouts WHERE layout_name = 'Repo Test Layout';
INSERT INTO seats (section_id, row_label, seat_number)
  SELECT s.section_id, 'A', n::text
  FROM sections s JOIN layouts l USING (layout_id), generate_series(1, 3) n
  WHERE l.layout_name = 'Repo Test Layout';
INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, event_status,
                    ticket_limit, starts_at, ends_at)
  SELECT o.org_id, l.venue_id, l.layout_id, sc.subcategory_id, 'Repo Test Event', 'published',
         4, '2030-01-01 20:00+00', '2030-01-01 23:00+00'
  FROM organizations o, layouts l, subcategories sc
  WHERE o.org_name = 'Repo Test Org' AND l.layout_name = 'Repo Test Layout'
    AND sc.subcategory_name = 'Repo Test Sub';
INSERT INTO artists (artist_name) VALUES ('Zeta Repo Band'), ('Alpha Repo Band');
INSERT INTO event_artists (event_id, artist_id)
  SELECT e.event_id, a.artist_id FROM events e, artists a
  WHERE e.event_name = 'Repo Test Event' AND a.artist_name LIKE '% Repo Band';
INSERT INTO teams (team_name, subcategory_id, venue_id)
  SELECT t, sc.subcategory_id, v.venue_id
  FROM (VALUES ('Repo Home'), ('Repo Away')) AS x (t), subcategories sc, venues v
  WHERE sc.subcategory_name = 'Repo Test Sub' AND v.venue_name = 'Repo Test Venue';
INSERT INTO event_matches (event_id, team1_id, team2_id, starts_at, ends_at)
  SELECT e.event_id, h.team_id, a.team_id, e.starts_at, e.ends_at
  FROM events e, teams h, teams a
  WHERE e.event_name = 'Repo Test Event' AND h.team_name = 'Repo Home' AND a.team_name = 'Repo Away';
INSERT INTO releases (event_id, release_name, release_type, price)
  SELECT event_id, r.name, r.type, r.price
  FROM events, (VALUES ('Standard', 'standard', 129.50), ('VIP', 'vip', 450.00),
                       ('Empty', 'standard', 10.00)) AS r (name, type, price)
  WHERE event_name = 'Repo Test Event';
INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
  SELECT r.release_id, r.event_id, '2029-06-01 10:00+00', '2030-01-01 20:00+00', NULL
  FROM releases r JOIN events e USING (event_id)
  WHERE e.event_name = 'Repo Test Event' AND r.release_name = 'Standard';
INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
  SELECT r.release_id, r.event_id, '2029-05-01 10:00+00', '2029-05-08 10:00+00', 'SECRET'
  FROM releases r JOIN events e USING (event_id)
  WHERE e.event_name = 'Repo Test Event' AND r.release_name = 'VIP';
INSERT INTO tickets (event_id, seat_id, release_id)
  SELECT e.event_id, st.seat_id, r.release_id
  FROM events e
  JOIN sections sec ON sec.layout_id = e.layout_id
  JOIN seats st ON st.section_id = sec.section_id
  JOIN releases r ON r.event_id = e.event_id AND r.release_name = 'Standard'
  WHERE e.event_name = 'Repo Test Event';
`

func TestEventDataReadsEverything(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()

	// With no arguments, pgx sends the whole script at once (several
	// statements in one round trip).
	if _, err := tx.Exec(ctx, fixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	// Mark one of the three tickets as held, so 2 are left available.
	var eventID int64
	if err := tx.QueryRow(ctx, `SELECT event_id FROM events WHERE event_name = 'Repo Test Event'`).Scan(&eventID); err != nil {
		t.Fatalf("find event: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE tickets SET ticket_status = 'held', held_price = 129.50, hold_id = $1
		WHERE ticket_id = (SELECT min(ticket_id) FROM tickets WHERE event_id = $2)`,
		newHold(t, tx, eventID), eventID); err != nil {
		t.Fatalf("hold a ticket: %v", err)
	}

	data, err := catalog.NewRepository(tx).EventData(ctx, eventID)
	if err != nil {
		t.Fatalf("EventData: %v", err)
	}

	e := data.Event
	if e.Name != "Repo Test Event" || e.Status != "published" || e.TicketLimit != 4 {
		t.Errorf("event = %+v", e)
	}
	if e.Venue.Name != "Repo Test Venue" || e.Venue.City != "Repo Test City" || e.Venue.Country != "Testland" {
		t.Errorf("venue = %+v", e.Venue)
	}
	if e.Category.Name != "Repo Test Category" || e.Subcategory.Name != "Repo Test Sub" {
		t.Errorf("category = %+v, subcategory = %+v", e.Category, e.Subcategory)
	}
	if e.StartsAt.Location().String() != "UTC" || e.StartsAt.Hour() != 20 {
		t.Errorf("StartsAt = %v, want 20:00 UTC", e.StartsAt)
	}

	if len(data.Performers) != 2 || data.Performers[0].Name != "Alpha Repo Band" {
		t.Errorf("performers = %+v, want 2, sorted by name", data.Performers)
	}
	if len(data.Matches) != 1 || data.Matches[0].Team1.Name != "Repo Home" || data.Matches[0].Team2.Name != "Repo Away" {
		t.Errorf("matches = %+v", data.Matches)
	}

	// Releases come back in release_id order: Standard, VIP, Empty (no
	// tickets at all: a total of 0).
	wantStock := []struct{ price, left, held, total int64 }{{12950, 2, 1, 3}, {45000, 0, 0, 0}, {1000, 0, 0, 0}}
	if len(data.Releases) != len(wantStock) {
		t.Fatalf("releases = %+v, want %d", data.Releases, len(wantStock))
	}
	for i, want := range wantStock {
		got := data.Releases[i]
		if got.PriceCents != want.price || got.AvailableTickets != want.left || got.HeldTickets != want.held || got.TotalTickets != want.total {
			t.Errorf("release %d = %d cents, %d left, %d held, %d in all; want %d cents, %d left, %d held, %d in all",
				i, got.PriceCents, got.AvailableTickets, got.HeldTickets, got.TotalTickets, want.price, want.left, want.held, want.total)
		}
	}

	// Windows come back by start time: the VIP presale first.
	if len(data.Windows) != 2 || !data.Windows[0].IsPresale || data.Windows[1].IsPresale {
		t.Errorf("windows = %+v, want the presale then the public window", data.Windows)
	}
}

// A ticket whose seat is not in the event's layout (the database can't
// refuse one) is not counted as stock: the "buyable now" rule ignores it
// too, so the event page never shows tickets nobody can buy.
func TestEventStockCountsOnlySeatsInTheLayout(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	if _, err := tx.Exec(ctx, fixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	// Another layout of the same venue, with one seat, and an available
	// Standard ticket on it.
	if _, err := tx.Exec(ctx, `
		INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
		  SELECT (SELECT org_id FROM organizations WHERE org_name = 'Repo Test Org'), venue_id, 'Repo Other Layout', 'y.png' FROM venues WHERE venue_name = 'Repo Test Venue';
		INSERT INTO sections (layout_id, section_name)
		  SELECT layout_id, 'Elsewhere' FROM layouts WHERE layout_name = 'Repo Other Layout';
		INSERT INTO seats (section_id, row_label, seat_number)
		  SELECT s.section_id, 'Z', '1' FROM sections s WHERE s.section_name = 'Elsewhere';
		INSERT INTO tickets (event_id, seat_id, release_id)
		  SELECT e.event_id, st.seat_id, r.release_id
		  FROM events e, seats st JOIN sections s USING (section_id), releases r
		  WHERE e.event_name = 'Repo Test Event' AND s.section_name = 'Elsewhere'
		    AND r.event_id = e.event_id AND r.release_name = 'Standard';
	`); err != nil {
		t.Fatalf("a ticket outside the layout: %v", err)
	}
	var eventID int64
	if err := tx.QueryRow(ctx, `SELECT event_id FROM events WHERE event_name = 'Repo Test Event'`).Scan(&eventID); err != nil {
		t.Fatalf("find event: %v", err)
	}

	data, err := catalog.NewRepository(tx).EventData(ctx, eventID)
	if err != nil {
		t.Fatalf("EventData: %v", err)
	}
	if got := data.Releases[0]; got.AvailableTickets != 3 || got.TotalTickets != 3 {
		t.Errorf("Standard has %d available, %d in all; want 3 and 3: the ticket outside the layout must not count", got.AvailableTickets, got.TotalTickets)
	}
}

// layoutFixture creates a layout with an empty section ("Box") and a section
// ("Main") whose rows and seats are inserted out of order, with numbers that
// sort wrongly as plain text ("10" before "2").
const layoutFixture = `
INSERT INTO cities (city_name, country) VALUES ('Layout Test City', 'Testland');
INSERT INTO venues (venue_name, city_id)
  SELECT 'Layout Test Venue', city_id FROM cities WHERE city_name = 'Layout Test City';
INSERT INTO organizations (org_name) VALUES ('Layout Test Org');
INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
  SELECT (SELECT org_id FROM organizations WHERE org_name = 'Layout Test Org'), venue_id, 'Layout Test', 'layouts/test.png' FROM venues WHERE venue_name = 'Layout Test Venue';
INSERT INTO sections (layout_id, section_name)
  SELECT layout_id, s FROM layouts, (VALUES ('Main'), ('Box')) AS x (s)
  WHERE layout_name = 'Layout Test';
INSERT INTO seats (section_id, row_label, seat_number, seat_rating)
  SELECT s.section_id, v.row_label, v.seat_number, v.rating
  FROM sections s JOIN layouts l USING (layout_id),
       (VALUES ('10', '1', 2), ('2', '10', 4), ('2', '2', NULL), ('2', '1', 4)) AS v (row_label, seat_number, rating)
  WHERE l.layout_name = 'Layout Test' AND s.section_name = 'Main';
`

func TestLayoutGroupsSeatsInMapOrder(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	if _, err := tx.Exec(ctx, layoutFixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	var layoutID int64
	if err := tx.QueryRow(ctx, `SELECT layout_id FROM layouts WHERE layout_name = 'Layout Test'`).Scan(&layoutID); err != nil {
		t.Fatalf("find layout: %v", err)
	}

	// No event uses the fixture's layout, so fans' Layout would return it
	// without seats: read it the organizer's way.
	l, err := catalog.NewRepository(tx).LayoutForOrganizer(ctx, layoutID)
	if err != nil {
		t.Fatalf("LayoutForOrganizer: %v", err)
	}

	if l.Name != "Layout Test" || l.ImagePath != "layouts/test.png" {
		t.Errorf("layout = %+v", l)
	}
	// Sections by name; the empty one is still listed, with no rows.
	if len(l.Sections) != 2 || l.Sections[0].Name != "Box" || l.Sections[1].Name != "Main" {
		t.Fatalf("sections = %+v, want Box then Main", l.Sections)
	}
	if rows := l.Sections[0].Rows; rows == nil || len(rows) != 0 {
		t.Errorf("Box rows = %#v, want an empty (not nil) slice", rows)
	}

	// Rows and seats in natural order: row 2 before row 10, seat 2 before 10.
	main := l.Sections[1]
	if len(main.Rows) != 2 || main.Rows[0].Label != "2" || main.Rows[1].Label != "10" {
		t.Fatalf("Main rows = %+v, want 2 then 10", main.Rows)
	}
	var numbers []string
	for _, s := range main.Rows[0].Seats {
		numbers = append(numbers, s.Number)
	}
	if len(numbers) != 3 || numbers[0] != "1" || numbers[1] != "2" || numbers[2] != "10" {
		t.Errorf("row 2 seats = %v, want [1 2 10]", numbers)
	}
	if r := main.Rows[0].Seats[1].Rating; r != nil {
		t.Errorf("seat 2-2 rating = %d, want nil", *r)
	}
	if r := main.Rows[0].Seats[0].Rating; r == nil || *r != 4 {
		t.Errorf("seat 2-1 rating = %v, want 4", r)
	}
}

// Public says whether fans may see the layout: an event fans can see (not
// a draft) uses it (6.5, decision 5).
func TestLayoutPublicFollowsItsEvents(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	if _, err := tx.Exec(ctx, layoutFixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	var layoutID, venueID, orgID, subID int64
	if err := tx.QueryRow(ctx, `SELECT layout_id, venue_id, org_id FROM layouts WHERE layout_name = 'Layout Test'`).Scan(&layoutID, &venueID, &orgID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `WITH c AS (INSERT INTO categories (category_name) VALUES ('Layout Test Cat') RETURNING category_id)
		INSERT INTO subcategories (category_id, subcategory_name) SELECT category_id, 'Layout Test Sub' FROM c RETURNING subcategory_id`).Scan(&subID); err != nil {
		t.Fatal(err)
	}
	rec := &recordingConn{Conn: tx}
	repo := catalog.NewRepository(rec)
	public := func() bool {
		t.Helper()
		rec.queries = nil
		l, err := repo.Layout(ctx, layoutID)
		if err != nil {
			t.Fatal(err)
		}
		// The seats are loaded only for fans' eyes: a hidden layout's 404
		// never runs the seat query (100,000 rows for a stadium).
		if ran := rec.ran("ListLayoutSeats"); ran != l.Public || (len(l.Sections) > 0) != l.Public {
			t.Errorf("public %v: seat query ran %v, %d sections", l.Public, ran, len(l.Sections))
		}
		return l.Public
	}
	addEvent := func(status string) {
		t.Helper()
		if _, err := tx.Exec(ctx, `INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, event_status, ticket_limit, starts_at, ends_at)
			VALUES ($1, $2, $3, $4, $5, $5, 4, now(), now() + interval '1 hour')`, orgID, venueID, layoutID, subID, status); err != nil {
			t.Fatal(err)
		}
	}
	if public() {
		t.Error("a layout no event uses is public")
	}
	// Its organization reads it with every seat all the same.
	if l, err := repo.LayoutForOrganizer(ctx, layoutID); err != nil || l.Public || len(l.Sections) == 0 {
		t.Errorf("LayoutForOrganizer of a hidden layout: public %v, %d sections, %v", l.Public, len(l.Sections), err)
	}
	addEvent("draft")
	if public() {
		t.Error("a layout only a draft uses is public")
	}
	addEvent("cancelled") // a cancelled event's page is still shown
	if !public() {
		t.Error("a layout a cancelled event uses is hidden")
	}
}

// recordingConn records the sqlc queries (by name) run through Query.
type recordingConn struct {
	catalog.Conn
	queries []string
}

func (c *recordingConn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.queries = append(c.queries, sql)
	return c.Conn.Query(ctx, sql, args...)
}

// ran says whether the sqlc query of that name ran (sqlc starts each
// query's text with "-- name: <Name> ").
func (c *recordingConn) ran(name string) bool {
	for _, q := range c.queries {
		if strings.HasPrefix(q, "-- name: "+name+" ") {
			return true
		}
	}
	return false
}

func TestLayoutNotFound(t *testing.T) {
	tx := testTx(t)

	_, err := catalog.NewRepository(tx).Layout(context.Background(), -1)

	if !apperr.IsKind(err, apperr.KindNotFound) {
		t.Errorf("err = %v, want NotFound", err)
	}
}

// Section detail reads one section with its own query; it must give exactly
// what the whole layout holds for that section, empty sections included.
func TestLayoutSectionMatchesTheWholeLayout(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	if _, err := tx.Exec(ctx, layoutFixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	var layoutID int64
	if err := tx.QueryRow(ctx, `SELECT layout_id FROM layouts WHERE layout_name = 'Layout Test'`).Scan(&layoutID); err != nil {
		t.Fatalf("find layout: %v", err)
	}
	repo := catalog.NewRepository(tx)

	layout, err := repo.LayoutForOrganizer(ctx, layoutID) // hidden: no event uses it
	if err != nil {
		t.Fatalf("LayoutForOrganizer: %v", err)
	}
	if len(layout.Sections) == 0 {
		t.Fatal("the fixture's layout has no sections")
	}
	for _, want := range layout.Sections {
		got, err := repo.LayoutSection(ctx, layoutID, want.ID)
		if err != nil {
			t.Fatalf("LayoutSection(%s): %v", want.Name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("LayoutSection(%s) =\n%+v\nwant\n%+v", want.Name, got, want)
		}
	}

	// A real section, but asked for under another layout, doesn't exist.
	mainID := layout.Sections[1].ID
	for name, ids := range map[string][2]int64{
		"section of another layout": {layoutID + 1000, mainID},
		"no such section":           {layoutID, -1},
	} {
		if _, err := repo.LayoutSection(ctx, ids[0], ids[1]); !apperr.IsKind(err, apperr.KindNotFound) {
			t.Errorf("%s: err = %v, want NotFound", name, err)
		}
	}
}

func TestEventSalesAndSectionTickets(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	if _, err := tx.Exec(ctx, fixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	var eventID, sectionID int64
	if err := tx.QueryRow(ctx, `
		SELECT e.event_id, s.section_id FROM events e JOIN sections s ON s.layout_id = e.layout_id
		WHERE e.event_name = 'Repo Test Event'`).Scan(&eventID, &sectionID); err != nil {
		t.Fatalf("find event and section: %v", err)
	}
	repo := catalog.NewRepository(tx)

	sales, err := repo.EventSales(ctx, eventID)
	if err != nil {
		t.Fatalf("EventSales: %v", err)
	}
	if sales.Status != "published" || sales.LayoutID == 0 {
		t.Errorf("sales = %+v", sales)
	}
	// Releases in release_id order, prices in cents.
	if len(sales.Releases) != 3 || sales.Releases[0].Name != "Standard" ||
		sales.Releases[0].PriceCents != 12950 || sales.Releases[1].Type != "vip" {
		t.Errorf("releases = %+v", sales.Releases)
	}
	if len(sales.Windows) != 2 {
		t.Errorf("windows = %+v, want 2", sales.Windows)
	}

	tickets, err := repo.SectionTickets(ctx, eventID, sectionID)
	if err != nil {
		t.Fatalf("SectionTickets: %v", err)
	}
	// The fixture's section has 3 seats, each with an available ticket.
	if len(tickets) != 3 || tickets[0].Status != "available" || tickets[0].SeatID >= tickets[1].SeatID {
		t.Errorf("tickets = %+v, want 3, sorted by seat", tickets)
	}

	// Another section (one with no tickets for this event) returns none.
	if none, err := repo.SectionTickets(ctx, eventID, -1); err != nil || len(none) != 0 {
		t.Errorf("unknown section: %+v, %v; want none", none, err)
	}
	if _, err := repo.EventSales(ctx, -1); !apperr.IsKind(err, apperr.KindNotFound) {
		t.Errorf("missing event: err = %v, want NotFound", err)
	}
}

func TestEventsOpeningSoon(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	if _, err := tx.Exec(ctx, fixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	repo := catalog.NewRepository(tx)
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// The fixture's public window opens 2029-06-01 10:00 UTC, and its VIP
	// presale 2029-05-01 10:00 UTC.
	tests := []struct {
		name     string
		from, to string
		want     int
	}{
		{"public window in range", "2029-06-01T09:50:00Z", "2029-06-01T10:05:00Z", 1},
		{"presale window in range", "2029-05-01T09:55:00Z", "2029-05-01T10:00:00Z", 1},
		{"nothing opens in range", "2029-06-01T10:00:01Z", "2029-06-02T00:00:00Z", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sales, err := repo.EventsOpeningSoon(ctx, at(tt.from), at(tt.to))
			if err != nil {
				t.Fatalf("EventsOpeningSoon: %v", err)
			}
			if len(sales) != tt.want {
				t.Fatalf("got %+v, want %d event(s)", sales, tt.want)
			}
			if tt.want == 1 && (sales[0].EventID == 0 || sales[0].LayoutID == 0) {
				t.Errorf("sale = %+v, want both IDs", sales[0])
			}
		})
	}

	// Only a published event is on sale, so only it is warmed; a draft, a
	// cancelled or (since 6.8) a postponed event sells to no one.
	for status, want := range map[string]int{"published": 1, "postponed": 0, "draft": 0, "cancelled": 0} {
		if _, err := tx.Exec(ctx, `UPDATE events SET event_status = $1 WHERE event_name = 'Repo Test Event'`, status); err != nil {
			t.Fatal(err)
		}
		sales, err := repo.EventsOpeningSoon(ctx, at("2029-06-01T09:50:00Z"), at("2029-06-01T10:05:00Z"))
		if err != nil || len(sales) != want {
			t.Errorf("%s: got %+v, %v; want %d event(s)", status, sales, err, want)
		}
	}
}

func TestEventDataNotFound(t *testing.T) {
	tx := testTx(t)

	_, err := catalog.NewRepository(tx).EventData(context.Background(), -1)

	if !apperr.IsKind(err, apperr.KindNotFound) {
		t.Errorf("err = %v, want NotFound", err)
	}
}

// The event page says all_held, end to end on the real schema (decided
// 2026-12-09, Step 4 design 4.6): two Standard tickets held and the third
// sold, none left anywhere, during Standard's public window → all_held,
// priced by the held Standard tickets (the sold one counts for nothing);
// the same once every window has closed → sales_ended (freed, they
// couldn't be bought). Every ticket sold during the window → sold_out. A
// ticket whose seat is outside the event's layout counts for nothing, like
// an available one (the stock query's layout condition): with only those,
// the release has no tickets yet, so the event is not_yet_on_sale.
func TestEventPageAllHeld(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	if _, err := tx.Exec(ctx, fixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	var eventID int64
	if err := tx.QueryRow(ctx, `SELECT event_id FROM events WHERE event_name = 'Repo Test Event'`).Scan(&eventID); err != nil {
		t.Fatalf("find event: %v", err)
	}
	holdID := newHold(t, tx, eventID)
	if _, err := tx.Exec(ctx, `UPDATE tickets SET ticket_status = 'held', held_price = 129.50, hold_id = $1 WHERE event_id = $2`,
		holdID, eventID); err != nil {
		t.Fatalf("hold every ticket: %v", err)
	}
	// sell marks tickets sold to the hold's fan: every one when all, else
	// only the highest ID.
	sell := func(all bool) {
		t.Helper()
		if _, err := tx.Exec(ctx, `
			UPDATE tickets SET ticket_status = 'sold', hold_id = NULL, held_price = NULL,
			       owner_id = (SELECT user_id FROM holds WHERE hold_id = $1), barcode = 'repo-' || ticket_id
			WHERE event_id = $2 AND ($3 OR ticket_id = (SELECT max(ticket_id) FROM tickets WHERE event_id = $2))`,
			holdID, eventID, all); err != nil {
			t.Fatalf("sell: %v", err)
		}
	}
	sell(false)
	page := func(at time.Time) catalog.EventPage {
		t.Helper()
		page, err := serviceAt(tx, at).EventPage(ctx, eventID)
		if err != nil {
			t.Fatalf("EventPage: %v", err)
		}
		return page
	}
	status := func(at time.Time) catalog.SaleStatus { t.Helper(); return page(at).SaleStatus }
	duringStandard := time.Date(2029, 7, 1, 0, 0, 0, 0, time.UTC)
	afterEveryWindow := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
	if p := page(duringStandard); p.SaleStatus != catalog.SaleAllHeld ||
		p.MinPriceCents == nil || *p.MinPriceCents != 12950 || p.MaxPriceCents == nil || *p.MaxPriceCents != 12950 {
		t.Errorf("every ticket held, Standard's window open: %q, prices %v to %v; want all_held, the held Standard's 12950",
			p.SaleStatus, p.MinPriceCents, p.MaxPriceCents)
	}
	if got := status(afterEveryWindow); got != catalog.SaleEnded {
		t.Errorf("every ticket held or sold, every window closed: %q; want sales_ended", got)
	}
	sell(true)
	if p := page(duringStandard); p.SaleStatus != catalog.SaleSoldOut || p.MinPriceCents != nil || p.MaxPriceCents != nil {
		t.Errorf("every ticket sold, Standard's window open: %q, prices %v to %v; want sold_out, no prices", p.SaleStatus, p.MinPriceCents, p.MaxPriceCents)
	}
	// Back to two held and one sold for the layout case.
	if _, err := tx.Exec(ctx, `
		UPDATE tickets SET ticket_status = 'held', held_price = 129.50, hold_id = $1, owner_id = NULL, barcode = NULL
		WHERE event_id = $2 AND ticket_id < (SELECT max(ticket_id) FROM tickets WHERE event_id = $2)`, holdID, eventID); err != nil {
		t.Fatalf("hold two again: %v", err)
	}

	// Move every ticket's seat outside the event's layout: they no longer
	// count, held, sold or not.
	if _, err := tx.Exec(ctx, `
		INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
		  SELECT (SELECT org_id FROM organizations WHERE org_name = 'Repo Test Org'), venue_id, 'Repo Other Layout', 'y.png' FROM venues WHERE venue_name = 'Repo Test Venue';
		UPDATE sections SET layout_id = (SELECT layout_id FROM layouts WHERE layout_name = 'Repo Other Layout')
		WHERE section_id IN (SELECT st.section_id FROM tickets t JOIN seats st USING (seat_id)
		                     JOIN events e USING (event_id) WHERE e.event_name = 'Repo Test Event');
	`); err != nil {
		t.Fatalf("move the seats: %v", err)
	}
	// No ticket counts, so the release has none yet: not_yet_on_sale, open
	// window or not (decided 2026-12-10, the third review of build step 7;
	// it was sold_out).
	if got := status(duringStandard); got != catalog.SaleNotYetOnSale {
		t.Errorf("only tickets outside the layout: %q; want not_yet_on_sale (Standard's window open, no tickets in it)", got)
	}
}

// newHold creates a fan and an active hold of theirs for the event, and
// returns the hold's ID (from RETURNING: another hold in the database can't
// be picked up by mistake).
func newHold(t *testing.T, tx pgx.Tx, eventID int64) int64 {
	t.Helper()
	var holdID int64
	err := tx.QueryRow(context.Background(), `
		WITH fan AS (
		  INSERT INTO users (email, password_hash, first_name, last_name)
		  VALUES ('repo-test@user.example', 'x', 'Repo', 'Test')
		  RETURNING user_id
		)
		INSERT INTO holds (user_id, event_id, expires_at)
		SELECT user_id, $1, now() + interval '10 minutes' FROM fan
		RETURNING hold_id`, eventID).Scan(&holdID)
	if err != nil {
		t.Fatalf("create a hold: %v", err)
	}
	return holdID
}
