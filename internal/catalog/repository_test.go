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
	"testing"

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
INSERT INTO organizations (org_name, org_email, password_hash)
  VALUES ('Repo Test Org', 'repo-test@org.example', 'x');
INSERT INTO cities (city_name, country) VALUES ('Repo Test City', 'Testland');
INSERT INTO venues (venue_name, city_id)
  SELECT 'Repo Test Venue', city_id FROM cities WHERE city_name = 'Repo Test City';
INSERT INTO categories (category_name) VALUES ('Repo Test Category');
INSERT INTO subcategories (category_id, subcategory_name)
  SELECT category_id, 'Repo Test Sub' FROM categories WHERE category_name = 'Repo Test Category';
INSERT INTO layouts (venue_id, layout_name, image_path)
  SELECT venue_id, 'Repo Test Layout', 'x.png' FROM venues WHERE venue_name = 'Repo Test Venue';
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
INSERT INTO release_windows (release_id, starts_at, ends_at, presale_code)
  SELECT r.release_id, '2029-06-01 10:00+00', '2030-01-01 20:00+00', NULL
  FROM releases r JOIN events e USING (event_id)
  WHERE e.event_name = 'Repo Test Event' AND r.release_name = 'Standard';
INSERT INTO release_windows (release_id, starts_at, ends_at, presale_code)
  SELECT r.release_id, '2029-05-01 10:00+00', '2029-05-08 10:00+00', 'SECRET'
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
	if _, err := tx.Exec(ctx, `
		INSERT INTO users (email, password_hash, first_name, last_name)
		  VALUES ('repo-test@user.example', 'x', 'Repo', 'Test');
		INSERT INTO holds (user_id, event_id, expires_at)
		  SELECT u.user_id, e.event_id, now() + interval '10 minutes'
		  FROM users u, events e
		  WHERE u.email = 'repo-test@user.example' AND e.event_name = 'Repo Test Event';
		UPDATE tickets SET ticket_status = 'held', held_price = 129.50,
		       hold_id = (SELECT max(hold_id) FROM holds)
		WHERE ticket_id = (SELECT min(t.ticket_id) FROM tickets t
		                   JOIN events e USING (event_id) WHERE e.event_name = 'Repo Test Event');
	`); err != nil {
		t.Fatalf("hold a ticket: %v", err)
	}

	var eventID int64
	if err := tx.QueryRow(ctx, `SELECT event_id FROM events WHERE event_name = 'Repo Test Event'`).Scan(&eventID); err != nil {
		t.Fatalf("find event: %v", err)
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

	// Releases come back in release_id order: Standard, VIP, Empty.
	wantStock := []struct{ price, left int64 }{{12950, 2}, {45000, 0}, {1000, 0}}
	if len(data.Releases) != len(wantStock) {
		t.Fatalf("releases = %+v, want %d", data.Releases, len(wantStock))
	}
	for i, want := range wantStock {
		got := data.Releases[i]
		if got.PriceCents != want.price || got.AvailableTickets != want.left {
			t.Errorf("release %d = %d cents, %d left; want %d cents, %d left",
				i, got.PriceCents, got.AvailableTickets, want.price, want.left)
		}
	}

	// Windows come back by start time: the VIP presale first.
	if len(data.Windows) != 2 || !data.Windows[0].IsPresale || data.Windows[1].IsPresale {
		t.Errorf("windows = %+v, want the presale then the public window", data.Windows)
	}
}

func TestEventDataNotFound(t *testing.T) {
	tx := testTx(t)

	_, err := catalog.NewRepository(tx).EventData(context.Background(), -1)

	if !apperr.IsKind(err, apperr.KindNotFound) {
		t.Errorf("err = %v, want NotFound", err)
	}
}
