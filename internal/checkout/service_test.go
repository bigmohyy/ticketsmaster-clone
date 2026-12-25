package checkout

// The holds service against the real schema: every check of POST /holds
// with its error code, the stale hold, GET's 410s, DELETE, and the races
// (Step 4 design 4.10). Rule tests run in a transaction rolled back at the
// end (Postgres's now() is then the transaction's start, the same for
// every query: a hold "past its expiry" is made with a negative length);
// race tests use committed rows and clean up after themselves. Skipped
// without DATABASE_URL; need the migrations applied.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

const testDuration = 10 * time.Minute

// testPool connects to the test database, or skips the test.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping test that needs a database")
	}
	pool, err := database.NewPool(context.Background(), url, database.DefaultOptions())
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// testTx is a transaction rolled back when the test ends.
func testTx(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := testPool(t).Begin(context.Background())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// testPolicy is the tests' hold policy: holds last testDuration, rush
// ones testRushDuration. The rush period is a minute, so the fixtures'
// windows, opened an hour ago, never put an event in rush; rush tests open
// a window of their own just now.
var testPolicy = HoldPolicy{
	Duration: testDuration, RushDuration: testRushDuration, RushRate: 100, RushPeriod: time.Minute,
	SpinLimit:       ratelimit.Rule{Name: "hold_spin", Limit: 5, Per: time.Hour},
	PresaleFailures: 5, PresaleWindow: 15 * time.Minute,
	PaymentExpiryGrace: testPaymentGrace,
}

// newPresaleStore is an empty presale lockout store for one test service.
func newPresaleStore() ratelimit.Lockout { return ratelimit.NewMemoryCeiling(1000) }

// testRushDuration is the tests' rush hold length.
const testRushDuration = 4 * time.Minute

// newTestService is a holds service on conn, without a cache (rush's time
// rule alone).
func newTestService(t *testing.T, conn Conn) *Service {
	t.Helper()
	s, err := NewService(NewRepository(conn), nil, nil, newPresaleStore(), testPolicy)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// fixture is one published event (ticket_limit 4) with a public release
// on sale now ($50.00) and one ticket per seat, all in section "S", row A.
type fixture struct {
	tag                string
	eventID, releaseID int64
	tickets            []int64 // sorted
}

func newFixture(t *testing.T, conn db.DBTX, seats int) fixture {
	t.Helper()
	return newFixtureTagged(t, conn, newFixtureTag(), seats)
}

// newFixtureTag returns a name no other fixture has, even in a parallel
// run: every row of a fixture is found by it.
func newFixtureTag() string {
	return "chk" + strconv.FormatInt(time.Now().UnixNano(), 36) + strconv.FormatUint(rand.Uint64(), 36)
}

// newFixtureTagged is newFixture with its tag chosen by the caller.
func newFixtureTagged(t *testing.T, conn db.DBTX, tag string, seats int) fixture {
	t.Helper()
	ctx := context.Background()
	_, err := conn.Exec(ctx, fmt.Sprintf(`
INSERT INTO organizations (org_name) VALUES ('%[1]s');
INSERT INTO cities (city_name, country) VALUES ('%[1]s', 'Testland');
INSERT INTO venues (venue_name, city_id) SELECT '%[1]s', city_id FROM cities WHERE city_name = '%[1]s';
INSERT INTO categories (category_name) VALUES ('%[1]s');
INSERT INTO subcategories (category_id, subcategory_name)
  SELECT category_id, '%[1]s' FROM categories WHERE category_name = '%[1]s';
INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
  SELECT (SELECT org_id FROM organizations WHERE org_name = '%[1]s'), venue_id, '%[1]s', 'x.png' FROM venues WHERE venue_name = '%[1]s';
INSERT INTO sections (layout_id, section_name) SELECT layout_id, 'S' FROM layouts WHERE layout_name = '%[1]s';
INSERT INTO seats (section_id, row_label, seat_number)
  SELECT s.section_id, 'A', n::text FROM sections s JOIN layouts l USING (layout_id), generate_series(1, %[2]d) n
  WHERE l.layout_name = '%[1]s'
  ORDER BY n; -- seat IDs follow the numbers, so tickets[i] is seat i+1
INSERT INTO events (org_id, venue_id, layout_id, subcategory_id, event_name, event_status, ticket_limit, starts_at, ends_at)
  SELECT o.org_id, l.venue_id, l.layout_id, sc.subcategory_id, '%[1]s', 'published', 4,
         now() + interval '30 days', now() + interval '30 days 3 hours'
  FROM organizations o, layouts l, subcategories sc
  WHERE o.org_name = '%[1]s' AND l.layout_name = '%[1]s' AND sc.subcategory_name = '%[1]s';
INSERT INTO releases (event_id, release_name, price) SELECT event_id, 'Standard', 50.00 FROM events WHERE event_name = '%[1]s';
INSERT INTO release_windows (release_id, event_id, starts_at, ends_at)
  SELECT r.release_id, r.event_id, now() - interval '1 hour', now() + interval '1 day'
  FROM releases r JOIN events e USING (event_id) WHERE e.event_name = '%[1]s';
INSERT INTO tickets (event_id, seat_id, release_id)
  SELECT e.event_id, st.seat_id, r.release_id
  FROM events e JOIN sections sec ON sec.layout_id = e.layout_id JOIN seats st ON st.section_id = sec.section_id
  JOIN releases r ON r.event_id = e.event_id
  WHERE e.event_name = '%[1]s'
  ORDER BY st.seat_id;`, tag, seats))
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	f := fixture{tag: tag}
	err = conn.QueryRow(ctx, `SELECT e.event_id, r.release_id FROM events e JOIN releases r USING (event_id) WHERE e.event_name = $1`,
		tag).Scan(&f.eventID, &f.releaseID)
	if err != nil {
		t.Fatalf("fixture IDs: %v", err)
	}
	rows, err := conn.Query(ctx, `SELECT ticket_id FROM tickets WHERE event_id = $1 ORDER BY ticket_id`, f.eventID)
	if err != nil {
		t.Fatal(err)
	}
	if f.tickets, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
		t.Fatal(err)
	}
	return f
}

// committedFixture is newFixture on the pool, deleted when the test ends
// with its holds and users. The cleanup is registered before anything is
// created, and finds every row by the fixture's tag, never by an ID read
// later: a fixture that fails halfway (its IDs never read), or a test
// failing right after it, still leaves nothing behind (found in review,
// 2026-12-10: the cleanup used to be registered only once newFixture had
// returned). Only a test binary that dies (go test's -timeout panic, a
// crash) skips every cleanup; those rows carry the "chk" prefix.
func committedFixture(t *testing.T, pool *pgxpool.Pool, seats int) fixture {
	t.Helper()
	tag := newFixtureTag()
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), fmt.Sprintf(`
DELETE FROM ticket_orders WHERE ticket_id IN (SELECT ticket_id FROM tickets WHERE event_id IN (SELECT event_id FROM events WHERE event_name = '%[1]s'));
DELETE FROM orders WHERE payment_id IN (SELECT payment_id FROM payments WHERE hold_id IN (SELECT hold_id FROM holds WHERE event_id IN (SELECT event_id FROM events WHERE event_name = '%[1]s')));
DELETE FROM payment_events WHERE payment_id IN (SELECT payment_id FROM payments WHERE hold_id IN (SELECT hold_id FROM holds WHERE event_id IN (SELECT event_id FROM events WHERE event_name = '%[1]s')));
DELETE FROM tickets WHERE event_id IN (SELECT event_id FROM events WHERE event_name = '%[1]s');
DELETE FROM payments WHERE hold_id IN (SELECT hold_id FROM holds WHERE event_id IN (SELECT event_id FROM events WHERE event_name = '%[1]s'));
DELETE FROM holds WHERE event_id IN (SELECT event_id FROM events WHERE event_name = '%[1]s');
DELETE FROM users WHERE email LIKE '%[1]s-%%';
DELETE FROM events WHERE event_name = '%[1]s';
DELETE FROM layouts WHERE layout_name IN ('%[1]s', '%[1]s-moved'); -- with moveToNewLayout's
DELETE FROM venues WHERE venue_name = '%[1]s';
DELETE FROM cities WHERE city_name = '%[1]s';
DELETE FROM subcategories WHERE subcategory_name = '%[1]s';
DELETE FROM categories WHERE category_name = '%[1]s';
DELETE FROM organizations WHERE org_name = '%[1]s';`, tag))
		if err != nil {
			t.Errorf("fixture cleanup: %v", err)
		}
	})
	return newFixtureTagged(t, pool, tag, seats)
}

// user creates a fan the committed fixture's cleanup deletes.
func (f fixture) user(t *testing.T, conn db.DBTX, name string) int64 {
	t.Helper()
	u, err := db.New(conn).CreateUser(context.Background(), db.CreateUserParams{
		Email: f.tag + "-" + name + "@test.invalid", PasswordHash: "x", FirstName: "Test", LastName: name,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	return u.UserID
}

// moveToRelease puts tickets in a new release ($80.00) whose only windows
// are windows: "public" (open now), "presale:CODE" (open now), "later"
// (opens tomorrow). None: a held-back release.
func (f fixture) moveToRelease(t *testing.T, conn db.DBTX, tickets []int64, windows ...string) int64 {
	t.Helper()
	ctx := context.Background()
	var releaseID int64
	err := conn.QueryRow(ctx, `INSERT INTO releases (event_id, release_name, price) VALUES ($1, $2, 80.00) RETURNING release_id`,
		f.eventID, "R"+strconv.FormatInt(time.Now().UnixNano(), 36)+strconv.FormatUint(rand.Uint64(), 36)).Scan(&releaseID)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range windows {
		var code *string
		starts := "now() - interval '1 hour'"
		switch {
		case w == "public":
		case w == "later":
			starts = "now() + interval '1 day'"
		case len(w) > 8 && w[:8] == "presale:":
			c := w[8:]
			code = &c
		default:
			t.Fatalf("unknown window %q", w)
		}
		_, err := conn.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
			VALUES ($1, $3, `+starts+`, now() + interval '2 days', $2)`, releaseID, code, f.eventID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Exec(ctx, `UPDATE tickets SET release_id = $1 WHERE ticket_id = ANY ($2)`, releaseID, tickets); err != nil {
		t.Fatal(err)
	}
	return releaseID
}

// ticketOutsideLayout adds a ticket for the event (its release) whose
// seat is in another layout of the same venue: the database allows it,
// the holds refuse it (decided 2026-12-03).
func (f fixture) ticketOutsideLayout(t *testing.T, conn db.DBTX) int64 {
	t.Helper()
	var id int64
	err := conn.QueryRow(context.Background(), `
WITH l AS (
  INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
  SELECT org_id, venue_id, layout_name || '-other', 'y.png' FROM layouts WHERE layout_name = $1
  RETURNING layout_id),
sec AS (INSERT INTO sections (layout_id, section_name) SELECT layout_id, 'Elsewhere' FROM l RETURNING section_id),
st AS (INSERT INTO seats (section_id, row_label, seat_number) SELECT section_id, 'Z', '1' FROM sec RETURNING seat_id)
INSERT INTO tickets (event_id, seat_id, release_id) SELECT $2, seat_id, $3 FROM st RETURNING ticket_id`,
		f.tag, f.eventID, f.releaseID).Scan(&id)
	if err != nil {
		t.Fatalf("ticket outside the layout: %v", err)
	}
	return id
}

// moveToNewLayout gives the event a new, empty layout of its venue (the
// database allows it): none of its tickets has a seat in the event's
// layout then.
func (f fixture) moveToNewLayout(t *testing.T, conn db.DBTX) {
	t.Helper()
	exec(t, conn, `
WITH l AS (
  INSERT INTO layouts (org_id, venue_id, layout_name, image_path)
  SELECT org_id, venue_id, layout_name || '-moved', 'z.png' FROM layouts WHERE layout_name = $1
  RETURNING layout_id)
UPDATE events SET layout_id = (SELECT layout_id FROM l) WHERE event_id = $2`, f.tag, f.eventID)
}

func exec(t *testing.T, conn db.DBTX, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// ticketState returns a ticket's status and hold.
func ticketState(t *testing.T, conn db.DBTX, id int64) (string, *int64) {
	t.Helper()
	var status string
	var hold *int64
	if err := conn.QueryRow(context.Background(), `SELECT ticket_status, hold_id FROM tickets WHERE ticket_id = $1`, id).Scan(&status, &hold); err != nil {
		t.Fatal(err)
	}
	return status, hold
}

// holdStatus returns a hold's status and whether ended_at is set.
func holdStatus(t *testing.T, conn db.DBTX, id int64) (string, bool) {
	t.Helper()
	var status string
	var ended *time.Time
	if err := conn.QueryRow(context.Background(), `SELECT hold_status, ended_at FROM holds WHERE hold_id = $1`, id).Scan(&status, &ended); err != nil {
		t.Fatal(err)
	}
	return status, ended != nil
}

// wantCode fails unless err is an apperr error with code.
func wantCode(t *testing.T, err error, code string) *apperr.Error {
	t.Helper()
	e, ok := apperr.As(err)
	if !ok || e.Code != code {
		t.Fatalf("err = %v; want code %q", err, code)
	}
	return e
}

// rawHold creates a hold directly, lasting d (negative: already past its
// expiry), and claims tickets for it.
func rawHold(t *testing.T, conn Conn, userID, eventID int64, d time.Duration, tickets ...int64) int64 {
	t.Helper()
	ctx := context.Background()
	repo := NewRepository(conn)
	id, _, _, err := repo.createHold(ctx, userID, eventID, d, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tickets) > 0 {
		found, err := repo.requestedTickets(ctx, tickets) // with their current releases
		if err != nil {
			t.Fatal(err)
		}
		if claimed, err := repo.claimTickets(ctx, eventID, id, found); err != nil || len(claimed) != len(tickets) {
			t.Fatalf("claim: %v, %v", claimed, err)
		}
	}
	return id
}

func TestCreateHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 4)
	fan := f.user(t, tx, "fan")
	s := newTestService(t, tx)

	var dbNow time.Time
	if err := tx.QueryRow(ctx, "SELECT now()").Scan(&dbNow); err != nil {
		t.Fatal(err)
	}
	// Asked for out of order: held and returned sorted.
	hold, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: []int64{f.tickets[2], f.tickets[0]}})
	if err != nil {
		t.Fatal(err)
	}
	if hold.ID == 0 || hold.EventID != f.eventID || hold.Status != "active" {
		t.Errorf("hold = %+v", hold)
	}
	if !hold.ExpiresAt.Equal(dbNow.Add(testDuration)) {
		t.Errorf("expires_at = %s; want Postgres's now() + 10m = %s", hold.ExpiresAt, dbNow.Add(testDuration))
	}
	if got := []int64{hold.Tickets[0].TicketID, hold.Tickets[1].TicketID}; len(hold.Tickets) != 2 || !slices.Equal(got, []int64{f.tickets[0], f.tickets[2]}) {
		t.Fatalf("tickets = %+v; want %d and %d, sorted", hold.Tickets, f.tickets[0], f.tickets[2])
	}
	tk := hold.Tickets[0]
	if tk.PriceCents != 5000 || tk.SectionName != "S" || tk.Row != "A" || tk.Number != "1" || tk.ReleaseID != f.releaseID || tk.ReleaseType != "standard" {
		t.Errorf("ticket = %+v", tk)
	}
	if hold.TotalCents() != 10000 {
		t.Errorf("total = %d; want 10000", hold.TotalCents())
	}
	for _, id := range []int64{f.tickets[0], f.tickets[2]} {
		if status, h := ticketState(t, tx, id); status != "held" || h == nil || *h != hold.ID {
			t.Errorf("ticket %d: %s, hold %v; want held by %d", id, status, h, hold.ID)
		}
	}
	if status, _ := ticketState(t, tx, f.tickets[1]); status != "available" {
		t.Errorf("an unrequested ticket is %s", status)
	}
}

// Every check of POST /holds, each with its code.
func TestCreateHoldChecks(t *testing.T) {
	tests := []struct {
		name string
		// setup changes the fixture and returns the request (fan and event
		// filled in when zero).
		setup func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput
		code  string // "" = created
	}{
		{"missing event", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			return CreateHoldInput{EventID: -1, TicketIDs: f.tickets[:1]}
		}, "event_not_found"},
		{"draft looks missing", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			exec(t, tx, `UPDATE events SET event_status = 'draft' WHERE event_id = $1`, f.eventID)
			return CreateHoldInput{TicketIDs: f.tickets[:1]}
		}, "event_not_found"},
		{"cancelled", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			exec(t, tx, `UPDATE events SET event_status = 'cancelled' WHERE event_id = $1`, f.eventID)
			return CreateHoldInput{TicketIDs: f.tickets[:1]}
		}, "not_on_sale"},
		{"postponed takes no new holds (6.8)", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			exec(t, tx, `UPDATE events SET event_status = 'postponed' WHERE event_id = $1`, f.eventID)
			return CreateHoldInput{TicketIDs: f.tickets[:1]}
		}, "not_on_sale"},
		{"more than ticket_limit", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			return CreateHoldInput{TicketIDs: f.tickets[:5]}
		}, "ticket_limit_exceeded"},
		{"more than ticket_limit is checked before the tickets", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			return CreateHoldInput{TicketIDs: slices.Concat(f.tickets[:4], []int64{1 << 60})}
		}, "ticket_limit_exceeded"},
		{"exactly ticket_limit", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			return CreateHoldInput{TicketIDs: f.tickets[:4]}
		}, ""},
		{"owned + requested over ticket_limit", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = ANY ($2)`,
				fan, f.tickets[:3])
			return CreateHoldInput{TicketIDs: f.tickets[3:5]}
		}, "ticket_limit_exceeded"},
		{"owned + requested at ticket_limit", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = ANY ($2)`,
				fan, f.tickets[:3])
			return CreateHoldInput{TicketIDs: f.tickets[3:4]}
		}, ""},
		{"no window open", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			f.moveToRelease(t, tx, f.tickets[1:2], "later")
			return CreateHoldInput{TicketIDs: f.tickets[:2]}
		}, "not_on_sale"},
		{"held back (no window)", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			f.moveToRelease(t, tx, f.tickets[:1])
			return CreateHoldInput{TicketIDs: f.tickets[:1]}
		}, "not_on_sale"},
		{"presale without a code", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			f.moveToRelease(t, tx, f.tickets[:1], "presale:FANS")
			return CreateHoldInput{TicketIDs: f.tickets[:2]}
		}, "presale_code_required"},
		{"presale with a wrong code", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			f.moveToRelease(t, tx, f.tickets[:1], "presale:FANS")
			return CreateHoldInput{TicketIDs: f.tickets[:1], PresaleCode: "FAN"}
		}, "wrong_presale_code"},
		{"presale with only spaces as the code", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			f.moveToRelease(t, tx, f.tickets[:1], "presale:FANS")
			return CreateHoldInput{TicketIDs: f.tickets[:1], PresaleCode: "   "}
		}, "presale_code_required"},
		{"presale code in another case, with spaces", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			f.moveToRelease(t, tx, f.tickets[:1], "presale:FANS2026")
			return CreateHoldInput{TicketIDs: f.tickets[:1], PresaleCode: " fANS2026 "}
		}, ""},
		{"presale with the right code", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			f.moveToRelease(t, tx, f.tickets[:1], "presale:VIP", "presale:FANS")
			return CreateHoldInput{TicketIDs: f.tickets[:2], PresaleCode: "FANS"}
		}, ""},
		{"a code ignored while a public window is open", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			f.moveToRelease(t, tx, f.tickets[:1], "presale:FANS", "public")
			return CreateHoldInput{TicketIDs: f.tickets[:2], PresaleCode: "anything"}
		}, ""},
		{"not on sale wins over a missing code", func(t *testing.T, tx pgx.Tx, f fixture, fan int64) CreateHoldInput {
			f.moveToRelease(t, tx, f.tickets[:1], "presale:FANS")
			f.moveToRelease(t, tx, f.tickets[1:2], "later")
			return CreateHoldInput{TicketIDs: f.tickets[:2]}
		}, "not_on_sale"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx := testTx(t)
			f := newFixture(t, tx, 6)
			fan := f.user(t, tx, "fan")
			in := tc.setup(t, tx, f, fan)
			in.UserID = fan
			if in.EventID == 0 {
				in.EventID = f.eventID
			}
			hold, err := newTestService(t, tx).CreateHold(context.Background(), in)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("err = %v; want the hold created", err)
				}
				if len(hold.Tickets) != len(in.TicketIDs) {
					t.Errorf("tickets = %+v; want %d", hold.Tickets, len(in.TicketIDs))
				}
				return
			}
			wantCode(t, err, tc.code)
			var holds int
			if err := tx.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE user_id = $1`, fan).Scan(&holds); err != nil || holds != 0 {
				t.Errorf("holds = %d (%v); want none left behind", holds, err)
			}
		})
	}
}

// Tickets missing, from another event, or with a seat outside the
// event's layout: 400, listed.
func TestCreateHoldTicketsNotInEvent(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 2)
	other := newFixture(t, tx, 1)
	outside := f.ticketOutsideLayout(t, tx)
	fan := f.user(t, tx, "fan")

	_, err := newTestService(t, tx).CreateHold(context.Background(), CreateHoldInput{
		UserID: fan, EventID: f.eventID, TicketIDs: []int64{f.tickets[0], other.tickets[0], outside, 1 << 60},
	})
	e := wantCode(t, err, "tickets_not_in_event")
	if got, want := e.Details["invalid_ticket_ids"], []int64{other.tickets[0], outside, 1 << 60}; !slices.Equal(got.([]int64), want) {
		t.Errorf("invalid_ticket_ids = %v; want %v", got, want)
	}
}

// A taken ticket: 409 with the list, and the fan keeps nothing (the hold
// and the free tickets are rolled back).
func TestCreateHoldTicketTaken(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 3)
	ann, bob := f.user(t, tx, "ann"), f.user(t, tx, "bob")
	rawHold(t, tx, ann, f.eventID, testDuration, f.tickets[1])

	_, err := newTestService(t, tx).CreateHold(context.Background(), CreateHoldInput{UserID: bob, EventID: f.eventID, TicketIDs: f.tickets})
	e := wantCode(t, err, "tickets_unavailable")
	if got := e.Details["unavailable_ticket_ids"].([]int64); !slices.Equal(got, f.tickets[1:2]) {
		t.Errorf("unavailable_ticket_ids = %v; want %v", got, f.tickets[1:2])
	}
	for _, id := range []int64{f.tickets[0], f.tickets[2]} {
		if status, _ := ticketState(t, tx, id); status != "available" {
			t.Errorf("ticket %d is %s; want available (rolled back)", id, status)
		}
	}
	var holds int
	if err := tx.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE user_id = $1`, bob).Scan(&holds); err != nil || holds != 0 {
		t.Errorf("Bob's holds = %d (%v); want none", holds, err)
	}
}

// One active hold per fan per event: 409 hold_exists with its ID,
// whatever seats are asked for; nothing is released.
func TestCreateHoldWhileOneIsActive(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 3)
	fan := f.user(t, tx, "fan")
	existing := rawHold(t, tx, fan, f.eventID, testDuration, f.tickets[0])

	_, err := newTestService(t, tx).CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[1:2]})
	e := wantCode(t, err, "hold_exists")
	if e.Details["hold_id"] != existing {
		t.Errorf("hold_id = %v; want %d", e.Details["hold_id"], existing)
	}
	if status, _ := holdStatus(t, tx, existing); status != "active" {
		t.Errorf("the existing hold is %s; want it untouched", status)
	}
	// Another event's hold is independent.
	other := newFixture(t, tx, 1)
	if _, err := newTestService(t, tx).CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: other.eventID, TicketIDs: other.tickets}); err != nil {
		t.Errorf("a hold for another event: %v", err)
	}
}

// A stale hold (active, past its expiry) is expired first, its seats
// freed, so the new hold can even take the same seats.
func TestCreateHoldExpiresTheStaleHold(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 3)
	fan := f.user(t, tx, "fan")
	stale := rawHold(t, tx, fan, f.eventID, -time.Second, f.tickets[0], f.tickets[1])

	hold, err := newTestService(t, tx).CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[1:3]})
	if err != nil {
		t.Fatal(err)
	}
	if status, ended := holdStatus(t, tx, stale); status != "expired" || !ended {
		t.Errorf("the stale hold: %s, ended_at set %v; want expired with ended_at", status, ended)
	}
	if status, _ := ticketState(t, tx, f.tickets[0]); status != "available" {
		t.Errorf("the stale hold's other seat is %s; want available", status)
	}
	if status, h := ticketState(t, tx, f.tickets[1]); status != "held" || *h != hold.ID {
		t.Errorf("the shared seat: %s, hold %v; want held by the new hold %d", status, h, hold.ID)
	}
}

// GET of a hold whose event went back to draft still answers 200
// (decided 2026-12-03, deliberately): the hold is the fan's own, and
// whether such holds are released is decided with step 6. PATCH and POST
// answer 404 event_not_found for a draft.
func TestGetHoldOfADraftEvent(t *testing.T) {
	tx := testTx(t)
	f := newFixture(t, tx, 1)
	fan := f.user(t, tx, "fan")
	id := rawHold(t, tx, fan, f.eventID, testDuration, f.tickets[0])
	exec(t, tx, `UPDATE events SET event_status = 'draft' WHERE event_id = $1`, f.eventID)
	if hold, err := newTestService(t, tx).GetHold(context.Background(), fan, id); err != nil || len(hold.Tickets) != 1 {
		t.Errorf("GET = %+v, %v; want the hold", hold, err)
	}
}

func TestGetHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 6)
	fan, other := f.user(t, tx, "fan"), f.user(t, tx, "other")
	s := newTestService(t, tx)

	active := rawHold(t, tx, fan, f.eventID, testDuration, f.tickets[0], f.tickets[1])
	hold, err := s.GetHold(ctx, fan, active)
	if err != nil {
		t.Fatal(err)
	}
	if hold.ID != active || hold.Status != "active" || len(hold.Tickets) != 2 || hold.TotalCents() != 10000 {
		t.Errorf("hold = %+v", hold)
	}
	if _, err := s.GetHold(ctx, other, active); err == nil {
		t.Error("another fan read the hold")
	} else {
		wantCode(t, err, "hold_not_found")
	}
	_, err = s.GetHold(ctx, fan, 1<<60)
	wantCode(t, err, "hold_not_found")

	// Ended holds, each with its own 410 (one event each: one active hold
	// per fan per event).
	for status, code := range map[string]string{"released": "hold_released", "expired": "hold_expired", "converted": "hold_converted"} {
		g := newFixture(t, tx, 1)
		id := rawHold(t, tx, fan, g.eventID, testDuration)
		exec(t, tx, `UPDATE holds SET hold_status = $1, ended_at = now() WHERE hold_id = $2`, status, id)
		_, err := s.GetHold(ctx, fan, id)
		wantCode(t, err, code)
	}
	// Active but past its expiry (the worker hasn't caught it): expired.
	g := newFixture(t, tx, 1)
	_, err = s.GetHold(ctx, fan, rawHold(t, tx, fan, g.eventID, -time.Second))
	wantCode(t, err, "hold_expired")
}

func TestReleaseHold(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 3)
	fan, other := f.user(t, tx, "fan"), f.user(t, tx, "other")
	s := newTestService(t, tx)
	id := rawHold(t, tx, fan, f.eventID, testDuration, f.tickets[0], f.tickets[1])

	err := s.ReleaseHold(ctx, other, id)
	wantCode(t, err, "hold_not_found")
	if status, _ := holdStatus(t, tx, id); status != "active" {
		t.Fatalf("another fan's DELETE left the hold %s", status)
	}

	if err := s.ReleaseHold(ctx, fan, id); err != nil {
		t.Fatal(err)
	}
	if status, ended := holdStatus(t, tx, id); status != "released" || !ended {
		t.Errorf("hold: %s, ended_at set %v; want released with ended_at", status, ended)
	}
	for _, tk := range f.tickets[:2] {
		if status, h := ticketState(t, tx, tk); status != "available" || h != nil {
			t.Errorf("ticket %d: %s, hold %v; want available", tk, status, h)
		}
	}
	// Again: still fine, nothing changes.
	if err := s.ReleaseHold(ctx, fan, id); err != nil {
		t.Errorf("a second DELETE: %v; want nil (idempotent)", err)
	}
	if status, _ := holdStatus(t, tx, id); status != "released" {
		t.Errorf("after a second DELETE: %s", status)
	}

	// Past its expiry: ended as expired.
	late := rawHold(t, tx, fan, f.eventID, -time.Second, f.tickets[2])
	if err := s.ReleaseHold(ctx, fan, late); err != nil {
		t.Fatal(err)
	}
	if status, _ := holdStatus(t, tx, late); status != "expired" {
		t.Errorf("a hold past its expiry was ended as %s; want expired", status)
	}
	if status, _ := ticketState(t, tx, f.tickets[2]); status != "available" {
		t.Errorf("its ticket is %s; want available", status)
	}
}

func TestPresaleCodeMatches(t *testing.T) {
	for _, tc := range []struct {
		code  string
		codes []string
		want  bool
	}{
		{"FANS", []string{"FANS"}, true},
		{"FANS", []string{"VIP", "FANS"}, true},
		{"FANS", []string{"FANS", "FANS"}, true},
		{"fans", []string{"FANS"}, true},     // case-insensitive
		{"  Fans\t", []string{"FANS"}, true}, // surrounding spaces trimmed
		{"FANS", []string{" fans "}, true},   // on both sides
		{"FA NS", []string{"FANS"}, false},   // inner spaces kept
		{"FAN", []string{"FANS"}, false},
		{"FANSS", []string{"FANS"}, false},
		{"FANS", nil, false},
		{"", []string{""}, true}, // the service never asks with ""
	} {
		if got := presaleCodeMatches(tc.code, tc.codes); got != tc.want {
			t.Errorf("presaleCodeMatches(%q, %q) = %v; want %v", tc.code, tc.codes, got, tc.want)
		}
	}
}

// A deadlock retries the transaction once, never more.
func TestInTxRetriesADeadlockOnce(t *testing.T) {
	tx := testTx(t)
	s := newTestService(t, tx)
	deadlock := &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}

	var calls int
	err := s.inTx(context.Background(), func(*Repository) error {
		calls++
		if calls == 1 {
			return deadlock
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Errorf("one deadlock: err %v after %d calls; want nil after 2", err, calls)
	}

	calls = 0
	err = s.inTx(context.Background(), func(*Repository) error { calls++; return deadlock })
	if !errors.Is(err, deadlock) || calls != 2 {
		t.Errorf("two deadlocks: err %v after %d calls; want the deadlock after 2", err, calls)
	}

	calls = 0
	other := errors.New("other")
	if err := s.inTx(context.Background(), func(*Repository) error { calls++; return other }); !errors.Is(err, other) || calls != 1 {
		t.Errorf("another error: err %v after %d calls; want it after 1 (no retry)", err, calls)
	}
}

// POST's transaction re-checks the event, the windows and ticket_limit
// (decided 2026-12-03): whatever another session changes after the checks
// before it (the beforeCreate hook) is caught there, and no hold is made.
func TestCreateHoldChecksInTheTransaction(t *testing.T) {
	tests := []struct {
		name   string
		change string // $1 the event, $2 the release, $3 the fan, $4 the tickets not asked for
		code   string
	}{
		{"the event was cancelled", `UPDATE events SET event_status = 'cancelled' WHERE event_id = $1 AND $2::bigint + $3::bigint + cardinality($4::bigint[]) > 0`, "not_on_sale"},
		{"the event went back to draft", `UPDATE events SET event_status = 'draft' WHERE event_id = $1 AND $2::bigint + $3::bigint + cardinality($4::bigint[]) > 0`, "event_not_found"},
		{"the window closed", `UPDATE release_windows SET ends_at = now() - interval '1 minute' WHERE release_id = $2 AND $1::bigint + $3::bigint + cardinality($4::bigint[]) > 0`, "not_on_sale"},
		{"ticket_limit was lowered below the request", `UPDATE events SET ticket_limit = 1 WHERE event_id = $1 AND $2::bigint + $3::bigint + cardinality($4::bigint[]) > 0`, "ticket_limit_exceeded"},
		// 3 owned + 2 asked for > 4: only the count in the transaction sees it.
		{"the fan bought tickets meanwhile", `UPDATE tickets SET ticket_status = 'sold', owner_id = $3, barcode = 'b' || ticket_id
			WHERE ticket_id = ANY ($4) AND event_id = $1 AND $2::bigint > 0`, "ticket_limit_exceeded"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPool(t)
			f := committedFixture(t, pool, 5)
			fan := f.user(t, pool, "fan")
			s := newTestService(t, pool)
			s.setHooks(testHooks{beforeCreate: func() { exec(t, pool, tc.change, f.eventID, f.releaseID, fan, f.tickets[2:]) }})

			_, err := s.CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:2]})
			wantCode(t, err, tc.code)
			var holds int
			if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE user_id = $1`, fan).Scan(&holds); err != nil || holds != 0 {
				t.Errorf("%d holds, %v; want none", holds, err)
			}
		})
	}
}

// A ticket moved to another release after POST's checks (at
// beforeCreate; here to a held-back release) is not claimed: 409
// tickets_unavailable listing it, and no hold is made (decided 2026-12-04).
func TestCreateHoldTicketMovedToAnotherRelease(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 2)
	fan := f.user(t, pool, "fan")
	s := newTestService(t, pool)
	s.setHooks(testHooks{beforeCreate: func() { f.moveToRelease(t, pool, f.tickets[1:]) }})

	_, err := s.CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets})
	e := wantCode(t, err, "tickets_unavailable")
	if got := e.Details["unavailable_ticket_ids"]; !slices.Equal(got.([]int64), f.tickets[1:]) {
		t.Errorf("unavailable_ticket_ids = %v; want %v", got, f.tickets[1:])
	}
	var holds int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE user_id = $1`, fan).Scan(&holds); err != nil || holds != 0 {
		t.Errorf("%d holds, %v; want none", holds, err)
	}
}

// A double submit (decided 2026-12-05): two POSTs of the same fan, 6
// tickets each, ticket_limit 8. Both pass the checks before the
// transaction (the fan owns nothing yet); the second's transaction then
// runs only after the first committed (the beforeCreate hook orders them),
// and after what else changed meanwhile. It creates its hold right after
// the event's check, so it meets the first hold on the unique index: 409
// hold_exists naming it, not a ticket_limit_exceeded counted with the
// first hold's 6 tickets, nor a not_on_sale from a window closed since.
func TestDoubleSubmitAnswersHoldExists(t *testing.T) {
	for _, tc := range []struct {
		name      string
		meanwhile string // after the first commits; $1 the release
	}{
		{"nothing else changed", ""},
		{"the window closed", `UPDATE release_windows SET ends_at = now() - interval '1 minute' WHERE release_id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPool(t)
			f := committedFixture(t, pool, 12)
			exec(t, pool, `UPDATE events SET ticket_limit = 8 WHERE event_id = $1`, f.eventID)
			fan := f.user(t, pool, "fan")
			s := newTestService(t, pool)
			var arrivals atomic.Int32
			bothChecked, firstDone := make(chan struct{}), make(chan struct{})
			wait := func(ch chan struct{}) {
				select {
				case <-ch:
				case <-time.After(10 * time.Second):
					t.Error("the hook waited 10 s")
				}
			}
			s.setHooks(testHooks{beforeCreate: func() {
				switch arrivals.Add(1) {
				case 1: // the first waits until the second has passed its checks
					wait(bothChecked)
				case 2: // the second goes on once the first has committed
					close(bothChecked)
					wait(firstDone)
				}
			}})

			var wg sync.WaitGroup
			var once sync.Once
			holds := make([]Hold, 2)
			errs := make([]error, 2)
			for i := range 2 {
				wg.Go(func() {
					holds[i], errs[i] = s.CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[i*6 : i*6+6]})
					once.Do(func() {
						if tc.meanwhile != "" {
							exec(t, pool, tc.meanwhile, f.releaseID)
						}
						close(firstDone)
					})
				})
			}
			wg.Wait()

			created, refused := 0, 1
			if errs[0] != nil {
				created, refused = 1, 0
			}
			if errs[created] != nil {
				t.Fatalf("errors %v; want one hold made", errs)
			}
			e := wantCode(t, errs[refused], "hold_exists")
			if e.Details["hold_id"] != holds[created].ID {
				t.Errorf("hold_id %v; want the hold made, %d", e.Details["hold_id"], holds[created].ID)
			}
		})
	}
}

// A double submit whose first POST rolls back (decided 2026-12-05,
// regression): the first POST has inserted its hold, uncommitted, and
// waits in its claim for a ticket another session locks; the second POST
// of the same fan waits on the unique index behind it. The other session
// then sells that ticket and commits: the first POST's claim finds it
// taken (409 tickets_unavailable) and rolls back its hold, and the second
// carries on as if alone, its hold made (201).
func TestDoubleSubmitFirstRollsBackSecondCarriesOn(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	fan, buyer := f.user(t, pool, "fan"), f.user(t, pool, "buyer")
	s := newTestService(t, pool)

	blocker, pid := blockerTx(t, pool)
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM tickets WHERE ticket_id = $1 FOR UPDATE`, f.tickets[0]); err != nil {
		t.Fatal(err)
	}
	var first, second error
	var secondHold Hold
	var wg sync.WaitGroup
	wg.Go(func() {
		_, first = s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:1]})
	})
	waitBlockedBy(t, pool, pid) // the first POST waits in its claim, its hold inserted
	wg.Go(func() {
		secondHold, second = s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[1:]})
	})
	waitBlockedBehindBlocked(t, pool, pid) // the second waits on the unique index, behind the first

	if _, err := blocker.Exec(ctx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $1, barcode = 'b' || ticket_id WHERE ticket_id = $2`, buyer, f.tickets[0]); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	wantCode(t, first, "tickets_unavailable")
	if second != nil || secondHold.ID == 0 || len(secondHold.Tickets) != 1 || secondHold.Tickets[0].TicketID != f.tickets[1] {
		t.Fatalf("second POST = %+v, %v; want its hold of ticket 1", secondHold, second)
	}
	var holds int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM holds WHERE user_id = $1`, fan).Scan(&holds); err != nil || holds != 1 {
		t.Errorf("%d holds, %v; want only the second's", holds, err)
	}
}

// waitBlockedBehindBlocked waits until some session waits for a session
// that itself waits for pid (a chain: pid → one → another).
func waitBlockedBehindBlocked(t *testing.T, pool *pgxpool.Pool, pid int) {
	t.Helper()
	for range 500 {
		var chained bool
		if err := pool.QueryRow(context.Background(), `
SELECT EXISTS (
  SELECT 1 FROM pg_stat_activity a, pg_stat_activity b
  WHERE $1::int = ANY (pg_blocking_pids(a.pid)) AND a.pid = ANY (pg_blocking_pids(b.pid)))`, pid).Scan(&chained); err != nil {
			t.Fatal(err)
		}
		if chained {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no session ever waited behind the blocked one")
}

// A ticket whose seat is no longer in the event's layout when POST claims
// it (the event moved to another layout at beforeCreate) is not claimed
// (decided 2026-12-05): 409 tickets_unavailable, no hold.
func TestCreateHoldEventMovedToAnotherLayout(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 2)
	fan := f.user(t, pool, "fan")
	s := newTestService(t, pool)
	s.setHooks(testHooks{beforeCreate: func() { f.moveToNewLayout(t, pool) }})

	_, err := s.CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets})
	e := wantCode(t, err, "tickets_unavailable")
	if got := e.Details["unavailable_ticket_ids"]; !slices.Equal(got.([]int64), f.tickets) {
		t.Errorf("unavailable_ticket_ids = %v; want %v", got, f.tickets)
	}
	var holds int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE user_id = $1`, fan).Scan(&holds); err != nil || holds != 0 {
		t.Errorf("%d holds, %v; want none", holds, err)
	}
}

// RACE: two POSTs from one fan at once make one hold; the other gets 409
// hold_exists naming it (the unique index, then the lookup).
func TestTwoHoldsFromOneFanAtOnce(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 4)
	s := newTestService(t, pool)

	for round := range 5 {
		// A new fan each round: the anti-spinning limit (build step 7)
		// counts one fan's ended holds per event.
		fan := f.user(t, pool, "fan"+strconv.Itoa(round))
		var wg sync.WaitGroup
		var created atomic.Int64
		errs := make([]error, 2)
		start := make(chan struct{})
		for i := range 2 {
			wg.Go(func() {
				<-start
				h, err := s.CreateHold(context.Background(), CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[i*2 : i*2+2]})
				if err == nil {
					created.Store(h.ID)
				}
				errs[i] = err
			})
		}
		close(start)
		wg.Wait()

		var failed []error
		for _, err := range errs {
			if err != nil {
				failed = append(failed, err)
			}
		}
		if len(failed) != 1 || created.Load() == 0 {
			t.Fatalf("round %d: errors %v; want exactly one hold and one 409", round, errs)
		}
		e := wantCode(t, failed[0], "hold_exists")
		if e.Details["hold_id"] != created.Load() {
			t.Errorf("round %d: hold_id %v; want the created hold %d", round, e.Details["hold_id"], created.Load())
		}
		if err := s.ReleaseHold(context.Background(), fan, created.Load()); err != nil {
			t.Fatal(err)
		}
	}
}

// RACE: fans asking for overlapping seats at once: every seat ends up in
// at most one hold, each fan gets all their seats or none, and nobody
// deadlocks.
func TestFansRacingForOverlappingSeats(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 4)
	s := newTestService(t, pool)
	asks := [][]int64{
		{f.tickets[0], f.tickets[1]},
		{f.tickets[1], f.tickets[2]},
		{f.tickets[2], f.tickets[3]},
		{f.tickets[3], f.tickets[0]},
		{f.tickets[0], f.tickets[2]},
	}
	for round := range 10 {
		// New fans each round: the anti-spinning limit (build step 7)
		// counts one fan's ended holds per event.
		fans := make([]int64, len(asks))
		for i := range asks {
			fans[i] = f.user(t, pool, "r"+strconv.Itoa(round)+"fan"+strconv.Itoa(i))
		}
		var wg sync.WaitGroup
		holds := make([]Hold, len(asks))
		errs := make([]error, len(asks))
		start := make(chan struct{})
		for i, ids := range asks {
			wg.Go(func() {
				<-start
				holds[i], errs[i] = s.CreateHold(context.Background(), CreateHoldInput{UserID: fans[i], EventID: f.eventID, TicketIDs: ids})
			})
		}
		close(start)
		wg.Wait()

		owner := map[int64]int{}
		for i, err := range errs {
			if err != nil {
				wantCode(t, err, "tickets_unavailable")
				continue
			}
			if len(holds[i].Tickets) != 2 {
				t.Errorf("round %d, fan %d: %d tickets; want both", round, i, len(holds[i].Tickets))
			}
			for _, tk := range holds[i].Tickets {
				if prev, taken := owner[tk.TicketID]; taken {
					t.Errorf("round %d: ticket %d held by fans %d and %d", round, tk.TicketID, prev, i)
				}
				owner[tk.TicketID] = i
			}
		}
		if len(owner) == 0 {
			t.Errorf("round %d: nobody got a seat", round)
		}
		for i, h := range holds {
			if errs[i] == nil {
				if err := s.ReleaseHold(context.Background(), fans[i], h.ID); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}
