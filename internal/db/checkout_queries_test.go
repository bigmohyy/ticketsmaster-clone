package db_test

// The holds queries (db/queries/checkout.sql) against the real schema:
// their rules, and the races that the design depends on (docs/api-design.md
// "Step 4 design" 4.4). Rule tests run in a rolled-back transaction; race
// tests need two connections and committed rows, so they clean up after
// themselves. Skipped without DATABASE_URL; need the migrations applied.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// holdFixture is one published event with a public release on sale now
// ($50.00) and one ticket per seat, all in one section.
type holdFixture struct {
	tag                           string
	eventID, releaseID, sectionID int64
	tickets                       []int64 // sorted
}

// createHoldFixture creates a holdFixture with seats tickets on conn (a
// test's transaction, or the pool for committed rows).
func createHoldFixture(t *testing.T, conn db.DBTX, seats int) holdFixture {
	t.Helper()
	ctx := context.Background()
	tag := "hold" + strconv.FormatInt(time.Now().UnixNano(), 36) + strconv.FormatUint(rand.Uint64(), 36)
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
  WHERE l.layout_name = '%[1]s';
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
  WHERE e.event_name = '%[1]s';`, tag, seats))
	if err != nil {
		t.Fatalf("hold fixture: %v", err)
	}
	f := holdFixture{tag: tag}
	err = conn.QueryRow(ctx, `SELECT e.event_id, r.release_id, s.section_id
		FROM events e JOIN releases r USING (event_id) JOIN sections s ON s.layout_id = e.layout_id
		WHERE e.event_name = $1`, tag).Scan(&f.eventID, &f.releaseID, &f.sectionID)
	if err != nil {
		t.Fatalf("hold fixture IDs: %v", err)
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

// committedHoldFixture is createHoldFixture on the pool, deleted when the
// test ends (with the holds made for it, and the users it created).
func committedHoldFixture(t *testing.T, pool *pgxpool.Pool, seats int) holdFixture {
	t.Helper()
	f := createHoldFixture(t, pool, seats)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), fmt.Sprintf(`
DELETE FROM tickets WHERE event_id = %[2]d;
DELETE FROM holds WHERE event_id = %[2]d;
DELETE FROM users WHERE email LIKE '%[1]s-%%';
DELETE FROM events WHERE event_id = %[2]d;
DELETE FROM layouts WHERE layout_name = '%[1]s';
DELETE FROM venues WHERE venue_name = '%[1]s';
DELETE FROM cities WHERE city_name = '%[1]s';
DELETE FROM subcategories WHERE subcategory_name = '%[1]s';
DELETE FROM categories WHERE category_name = '%[1]s';
DELETE FROM organizations WHERE org_name = '%[1]s';`, f.tag, f.eventID))
		if err != nil {
			t.Errorf("hold fixture cleanup: %v", err)
		}
	})
	return f
}

// fixtureUser creates a user whose email the committed fixture's cleanup
// deletes.
func fixtureUser(t *testing.T, q *db.Queries, f holdFixture, name string) int64 {
	t.Helper()
	u, err := q.CreateUser(context.Background(), db.CreateUserParams{
		Email: f.tag + "-" + name + "@test.invalid", PasswordHash: testPasswordHash, FirstName: "Test", LastName: name,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	return u.UserID
}

// createHold starts a hold lasting d (negative: already past its expiry).
func createHold(t *testing.T, q *db.Queries, userID, eventID int64, d time.Duration) int64 {
	t.Helper()
	h, err := q.CreateHold(context.Background(), db.CreateHoldParams{UserID: userID, EventID: eventID, DurationMs: d.Milliseconds()})
	if err != nil {
		t.Fatalf("CreateHold: %v", err)
	}
	return h.HoldID
}

// inRelease gives ClaimTickets' release_ids for tickets all in release.
func inRelease(release int64, tickets []int64) []int64 {
	ids := make([]int64, len(tickets))
	for i := range ids {
		ids[i] = release
	}
	return ids
}

func claimedIDs(rows []db.ClaimTicketsRow) []int64 {
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.TicketID
	}
	slices.Sort(ids)
	return ids
}

// A claim holds only tickets still available, copies the release's price
// into held_price, and returns each ticket's section; the caller rolls
// back when fewer came back than it asked for.
func TestClaimTickets(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 3)
	ann, bob := createTestUser(t, q, "ann").UserID, createTestUser(t, q, "bob").UserID

	annHold := createHold(t, q, ann, f.eventID, 10*time.Minute)
	rows, err := q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: f.tickets[:2], ReleaseIds: inRelease(f.releaseID, f.tickets[:2]), HoldID: annHold})
	if err != nil || !slices.Equal(claimedIDs(rows), f.tickets[:2]) || rows[0].SectionID != f.sectionID {
		t.Fatalf("Ann's claim = %+v, %v; want tickets 1-2 in the section", rows, err)
	}
	var status string
	var price float64
	var holdID int64
	if err := tx.QueryRow(ctx, `SELECT ticket_status, held_price, hold_id FROM tickets WHERE ticket_id = $1`, f.tickets[0]).
		Scan(&status, &price, &holdID); err != nil || status != "held" || price != 50 || holdID != annHold {
		t.Errorf("a claimed ticket: %s, %v, hold %d, %v; want held at 50.00 by Ann's hold", status, price, holdID, err)
	}

	// Bob asks for tickets 2 and 3: only 3 is still available.
	bobHold := createHold(t, q, bob, f.eventID, 10*time.Minute)
	rows, err = q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: f.tickets[1:], ReleaseIds: inRelease(f.releaseID, f.tickets[1:]), HoldID: bobHold})
	if err != nil || !slices.Equal(claimedIDs(rows), f.tickets[2:]) {
		t.Errorf("Bob's claim = %v, %v; want only ticket 3 (fewer than asked: the caller rolls back)", claimedIDs(rows), err)
	}

	// A ticket of another event is never claimed, even by its ID.
	other := createHoldFixture(t, tx, 1)
	rows, err = q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: other.tickets, ReleaseIds: inRelease(f.releaseID, other.tickets), HoldID: bobHold})
	if err != nil || len(rows) != 0 {
		t.Errorf("another event's ticket: %v, %v; want none", claimedIDs(rows), err)
	}

	// Nothing is claimed for a hold that has ended, or for another event's
	// hold, though the tickets are available: the last claim, for an
	// active hold of the event, gets them.
	free := createHoldFixture(t, tx, 2)
	carl := createTestUser(t, q, "carl").UserID
	ended := createHold(t, q, carl, free.eventID, 10*time.Minute)
	if _, err := q.EndHold(ctx, db.EndHoldParams{HoldID: ended, Status: "released"}); err != nil {
		t.Fatal(err)
	}
	rows, err = q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: free.eventID, TicketIds: free.tickets, ReleaseIds: inRelease(free.releaseID, free.tickets), HoldID: ended})
	if err != nil || len(rows) != 0 {
		t.Errorf("a claim for an ended hold: %v, %v; want none", claimedIDs(rows), err)
	}
	otherEvents := createHold(t, q, carl, other.eventID, 10*time.Minute)
	rows, err = q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: free.eventID, TicketIds: free.tickets, ReleaseIds: inRelease(free.releaseID, free.tickets), HoldID: otherEvents})
	if err != nil || len(rows) != 0 {
		t.Errorf("a claim for another event's hold: %v, %v; want none", claimedIDs(rows), err)
	}
	active := createHold(t, q, carl, free.eventID, 10*time.Minute)
	rows, err = q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: free.eventID, TicketIds: free.tickets, ReleaseIds: inRelease(free.releaseID, free.tickets), HoldID: active})
	if err != nil || !slices.Equal(claimedIDs(rows), free.tickets) {
		t.Errorf("a claim for an active hold of the event: %v, %v; want both tickets (they were available)", claimedIDs(rows), err)
	}

	// A ticket no longer in the release the caller checked (moved since) is
	// not claimed, though available; the others are.
	moved := createHoldFixture(t, tx, 2)
	dan := createTestUser(t, q, "dan").UserID
	danHold := createHold(t, q, dan, moved.eventID, 10*time.Minute)
	var otherRelease int64
	if err := tx.QueryRow(ctx, `INSERT INTO releases (event_id, release_name, price) VALUES ($1, 'moved', 80.00) RETURNING release_id`,
		moved.eventID).Scan(&otherRelease); err != nil {
		t.Fatal(err)
	}
	rows, err = q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: moved.eventID, TicketIds: moved.tickets,
		ReleaseIds: []int64{moved.releaseID, otherRelease}, HoldID: danHold})
	if err != nil || !slices.Equal(claimedIDs(rows), moved.tickets[:1]) {
		t.Errorf("a claim with the second ticket's release out of date: %v, %v; want only the first", claimedIDs(rows), err)
	}

	// A ticket whose seat is in another event's layout (the database
	// allows it: here a seat of f's event) is not claimed, though
	// available: the seat's layout is in use, just not this event's.
	var outside int64
	if err := tx.QueryRow(ctx, `
INSERT INTO tickets (event_id, seat_id, release_id)
SELECT $1, seat_id, $2 FROM tickets WHERE ticket_id = $3
RETURNING ticket_id`, moved.eventID, moved.releaseID, f.tickets[0]).Scan(&outside); err != nil {
		t.Fatal(err)
	}
	rows, err = q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: moved.eventID, TicketIds: []int64{outside},
		ReleaseIds: []int64{moved.releaseID}, HoldID: danHold})
	if err != nil || len(rows) != 0 {
		t.Errorf("a ticket outside the event's layout: %v, %v; want none claimed", claimedIDs(rows), err)
	}
}

// Freeing makes a hold's tickets available again, some of them
// (FreeHoldTickets) or all (FreeAllHoldTickets), and touches no other
// hold's.
func TestFreeHoldTickets(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 4)
	ann, bob := createTestUser(t, q, "ann").UserID, createTestUser(t, q, "bob").UserID
	annHold, bobHold := createHold(t, q, ann, f.eventID, time.Minute), createHold(t, q, bob, f.eventID, time.Minute)
	if _, err := q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: f.tickets[:3], ReleaseIds: inRelease(f.releaseID, f.tickets[:3]), HoldID: annHold}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: f.tickets[3:], ReleaseIds: inRelease(f.releaseID, f.tickets[3:]), HoldID: bobHold}); err != nil {
		t.Fatal(err)
	}

	freed, err := q.FreeHoldTickets(ctx, db.FreeHoldTicketsParams{HoldID: annHold, TicketIds: []int64{f.tickets[1], f.tickets[3]}})
	if err != nil || len(freed) != 1 || freed[0].TicketID != f.tickets[1] || freed[0].SectionID != f.sectionID {
		t.Errorf("freeing ticket 2 (and Bob's 4) from Ann's hold = %+v, %v; want ticket 2 only", freed, err)
	}
	freed, err = q.FreeHoldTickets(ctx, db.FreeHoldTicketsParams{HoldID: annHold, TicketIds: []int64{}})
	if err != nil || len(freed) != 0 {
		t.Errorf("freeing an empty list = %+v, %v; want nothing freed", freed, err)
	}
	all, err := q.FreeAllHoldTickets(ctx, annHold)
	if err != nil || len(all) != 2 {
		t.Errorf("freeing the rest of Ann's hold = %+v, %v; want tickets 1 and 3", all, err)
	}
	var available int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE event_id = $1 AND ticket_status = 'available'
		AND hold_id IS NULL AND held_price IS NULL`, f.eventID).Scan(&available); err != nil || available != 3 {
		t.Errorf("%d clean available tickets, %v; want 3 (Bob's still held)", available, err)
	}
}

// sellTicket marks a held ticket sold to owner, the way the payment
// webhook's conversion will (step 5): owner and ticket code set. Its
// hold_id is left in place, the worst case for the queries that free a
// hold's tickets.
func sellTicket(t *testing.T, tx pgx.Tx, ticketID, owner int64) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), `UPDATE tickets SET ticket_status = 'sold', owner_id = $2, barcode = 'CODE-' || $1::text
		WHERE ticket_id = $1 AND ticket_status = 'held'`, ticketID, owner); err != nil {
		t.Fatalf("sell ticket %d: %v", ticketID, err)
	}
}

// soldState returns a ticket's status, owner, ticket code and hold.
func soldState(t *testing.T, tx pgx.Tx, ticketID int64) (status string, owner *int64, code *string, hold *int64) {
	t.Helper()
	if err := tx.QueryRow(context.Background(), `SELECT ticket_status, owner_id, barcode, hold_id FROM tickets WHERE ticket_id = $1`, ticketID).
		Scan(&status, &owner, &code, &hold); err != nil {
		t.Fatal(err)
	}
	return status, owner, code, hold
}

// Freeing a hold's tickets never touches a sold one (open-items, before
// step 5): FreeHoldTickets and FreeAllHoldTickets free only held tickets,
// so a ticket the webhook sold keeps its status, owner and ticket code
// even if it still points at the hold, asked for by ID or not.
func TestFreeingNeverTouchesASoldTicket(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 3)
	ann := createTestUser(t, q, "ann").UserID
	hold := createHold(t, q, ann, f.eventID, time.Minute)
	if _, err := q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: f.tickets, ReleaseIds: inRelease(f.releaseID, f.tickets), HoldID: hold}); err != nil {
		t.Fatal(err)
	}
	sold := f.tickets[0]
	sellTicket(t, tx, sold, ann)
	wantSold := func(after string) {
		t.Helper()
		status, owner, code, h := soldState(t, tx, sold)
		if status != "sold" || owner == nil || *owner != ann || code == nil || *code != "CODE-"+strconv.FormatInt(sold, 10) || h == nil || *h != hold {
			t.Errorf("the sold ticket after %s: %s, owner %v, code %v, hold %v; want sold to Ann, untouched", after, status, owner, code, h)
		}
	}

	freed, err := q.FreeHoldTickets(ctx, db.FreeHoldTicketsParams{HoldID: hold, TicketIds: []int64{sold, f.tickets[1]}})
	if err != nil || len(freed) != 1 || freed[0].TicketID != f.tickets[1] {
		t.Errorf("FreeHoldTickets of the sold ticket and a held one = %+v, %v; want only the held one", freed, err)
	}
	wantSold("FreeHoldTickets")
	all, err := q.FreeAllHoldTickets(ctx, hold)
	if err != nil || len(all) != 1 || all[0].TicketID != f.tickets[2] {
		t.Errorf("FreeAllHoldTickets = %+v, %v; want only the last held one", all, err)
	}
	wantSold("FreeAllHoldTickets")
}

// A hold ends once: ended_at is set then, and a later EndHold changes
// nothing (the anti-spinning count relies on it). Postgres refuses an
// ended hold without ended_at, and an active one with it.
func TestEndHoldSetsEndedAtOnce(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 1)
	hold := createHold(t, q, createTestUser(t, q, "ender").UserID, f.eventID, time.Minute)

	if n, err := q.EndHold(ctx, db.EndHoldParams{HoldID: hold, Status: "expired"}); n != 1 || err != nil {
		t.Fatalf("EndHold = %d, %v; want 1", n, err)
	}
	var first time.Time
	if err := tx.QueryRow(ctx, `SELECT ended_at FROM holds WHERE hold_id = $1`, hold).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if n, err := q.EndHold(ctx, db.EndHoldParams{HoldID: hold, Status: "released"}); n != 0 || err != nil {
		t.Errorf("EndHold again = %d, %v; want 0", n, err)
	}
	var status string
	var again time.Time
	if err := tx.QueryRow(ctx, `SELECT hold_status, ended_at FROM holds WHERE hold_id = $1`, hold).Scan(&status, &again); err != nil ||
		status != "expired" || !again.Equal(first) {
		t.Errorf("after a second EndHold: %s, %s; want expired, %s unchanged", status, again, first)
	}

	for name, sql := range map[string]string{
		"ended without ended_at": `UPDATE holds SET hold_status = 'released', ended_at = NULL WHERE hold_id = $1`,
		"active with ended_at":   `UPDATE holds SET hold_status = 'active' WHERE hold_id = $1`,
	} {
		_, err := tx.Exec(ctx, "SAVEPOINT c")
		if err == nil {
			_, err = tx.Exec(ctx, sql, hold)
		}
		if code, constraint := pgCode(err); code != "23514" || constraint != "holds_ended_at_iff_ended" {
			t.Errorf("%s: %v; want holds_ended_at_iff_ended", name, err)
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT c"); err != nil {
			t.Fatal(err)
		}
	}
}

// The locks: LockHold finds only the fan's own hold and says whether it is
// past its expiry by Postgres's clock; LockActiveHold finds the active one
// for an event; LockHoldForExpiry only an active hold that is due.
func TestLockHoldQueries(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 1)
	ann, bob := createTestUser(t, q, "ann").UserID, createTestUser(t, q, "bob").UserID
	live := createHold(t, q, ann, f.eventID, 10*time.Minute)
	due := createHold(t, q, bob, f.eventID, -time.Second)

	if h, err := q.LockHold(ctx, db.LockHoldParams{HoldID: live, UserID: ann}); err != nil || h.PastExpiry || h.HoldStatus != "active" {
		t.Errorf("Ann's live hold = %+v, %v; want active, not past expiry", h, err)
	}
	if _, err := q.LockHold(ctx, db.LockHoldParams{HoldID: live, UserID: bob}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("Ann's hold, as Bob: %v; want not found", err)
	}
	if h, err := q.LockActiveHold(ctx, db.LockActiveHoldParams{UserID: bob, EventID: f.eventID}); err != nil || h.HoldID != due || !h.PastExpiry {
		t.Errorf("Bob's active hold = %+v, %v; want the due one, past expiry", h, err)
	}
	if _, err := q.LockHoldForExpiry(ctx, live); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("expiry lock on a live hold: %v; want not found", err)
	}
	if h, err := q.LockHoldForExpiry(ctx, due); err != nil || h.HoldID != due {
		t.Errorf("expiry lock on a due hold = %+v, %v; want it", h, err)
	}
	if _, err := q.EndHold(ctx, db.EndHoldParams{HoldID: due, Status: "released"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.LockHoldForExpiry(ctx, due); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("expiry lock on a released hold: %v; want not found (re-checked)", err)
	}
	if _, err := q.LockActiveHold(ctx, db.LockActiveHoldParams{UserID: bob, EventID: f.eventID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("Bob's active hold after release: %v; want none", err)
	}
}

// ticket_limit counts the tickets a fan owns for the event plus those in
// their active hold (decided 2026-12-03, 2A); nothing else.
func TestCountTicketsTowardLimit(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 6)
	ann, bob := createTestUser(t, q, "ann").UserID, createTestUser(t, q, "bob").UserID

	// Ann owns ticket 1, holds 2 and 3; an ended hold of hers had 4 (freed
	// since), and Bob holds 5.
	if _, err := tx.Exec(ctx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $2, barcode = $3 WHERE ticket_id = $1`,
		f.tickets[0], ann, f.tag+"-barcode"); err != nil {
		t.Fatal(err)
	}
	old := createHold(t, q, ann, f.eventID, time.Minute)
	if _, err := q.EndHold(ctx, db.EndHoldParams{HoldID: old, Status: "released"}); err != nil {
		t.Fatal(err)
	}
	annHold := createHold(t, q, ann, f.eventID, time.Minute)
	bobHold := createHold(t, q, bob, f.eventID, time.Minute)
	for hold, ids := range map[int64][]int64{annHold: f.tickets[1:3], bobHold: f.tickets[4:5]} {
		if _, err := q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: ids, ReleaseIds: inRelease(f.releaseID, ids), HoldID: hold}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := q.CountTicketsTowardLimit(ctx, db.CountTicketsTowardLimitParams{EventID: f.eventID, UserID: ann}); n != 3 || err != nil {
		t.Errorf("Ann's count = %d, %v; want 3 (1 owned + 2 held)", n, err)
	}
	if n, err := q.CountTicketsTowardLimit(ctx, db.CountTicketsTowardLimitParams{EventID: f.eventID, UserID: bob}); n != 1 || err != nil {
		t.Errorf("Bob's count = %d, %v; want 1", n, err)
	}

	// A ticket sold out of Ann's still-active hold to Bob, keeping its
	// hold_id (the schema allows it): it counts as Bob's, not as Ann's
	// held ticket too.
	if _, err := tx.Exec(ctx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $2, barcode = $3 WHERE ticket_id = $1`,
		f.tickets[2], bob, f.tag+"-barcode2"); err != nil {
		t.Fatal(err)
	}
	if n, err := q.CountTicketsTowardLimit(ctx, db.CountTicketsTowardLimitParams{EventID: f.eventID, UserID: ann}); n != 2 || err != nil {
		t.Errorf("Ann's count after the sale = %d, %v; want 2 (1 owned + 1 held)", n, err)
	}
	if n, err := q.CountTicketsTowardLimit(ctx, db.CountTicketsTowardLimitParams{EventID: f.eventID, UserID: bob}); n != 2 || err != nil {
		t.Errorf("Bob's count after the sale = %d, %v; want 2 (1 owned + 1 held)", n, err)
	}
}

// The anti-spinning limit counts holds that ended expired or released
// within the window, by ended_at; paid (converted) holds, active holds,
// older ones and another event's don't count. At or over the limit it
// answers how long until one more hold may start: when the limit-th most
// recent leaves the window (with exactly the limit, the oldest counted).
func TestHoldSpinRetryIn(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 1)
	other := createHoldFixture(t, tx, 1)
	fan := createTestUser(t, q, "spinner").UserID

	end := func(eventID int64, status string, ago time.Duration) {
		t.Helper()
		h := createHold(t, q, fan, eventID, time.Minute)
		if _, err := q.EndHold(ctx, db.EndHoldParams{HoldID: h, Status: status}); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE holds SET ended_at = now() - $2 * interval '1 second' WHERE hold_id = $1`,
			h, ago.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	end(f.eventID, "expired", 50*time.Minute) // the oldest counted
	end(f.eventID, "released", 10*time.Minute)
	end(f.eventID, "expired", time.Minute)
	end(f.eventID, "converted", 5*time.Minute)    // paid: never counted
	end(f.eventID, "expired", 2*time.Hour)        // too old
	end(other.eventID, "expired", time.Minute)    // another event
	createHold(t, q, fan, f.eventID, time.Minute) // active: not ended

	retryIn := func(limit int32, window time.Duration) (time.Duration, bool) {
		t.Helper()
		ms, err := q.HoldSpinRetryIn(ctx, db.HoldSpinRetryInParams{UserID: fan, EventID: f.eventID, WindowMs: window.Milliseconds(), SpinLimit: limit})
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false
		}
		if err != nil {
			t.Fatal(err)
		}
		return time.Duration(ms) * time.Millisecond, true
	}
	for _, tc := range []struct {
		limit int32
		want  time.Duration // 0: under the limit
	}{
		{4, 0},                // 3 counted
		{3, 10 * time.Minute}, // the 3rd newest, 50 minutes ago, leaves the hour in 10
		{2, 50 * time.Minute}, // over the limit: the 2nd newest, 10 minutes ago, leaves in 50
		{1, 59 * time.Minute}, // the newest, a minute ago
	} {
		got, limited := retryIn(tc.limit, time.Hour)
		if limited != (tc.want > 0) || (limited && (got < tc.want-time.Second || got > tc.want)) {
			t.Errorf("limit %d: retry in %s, limited %v; want %s", tc.limit, got, limited, tc.want)
		}
	}
	if _, limited := retryIn(1, time.Second); limited {
		t.Error("a 1 s window: limited; want none counted")
	}
}

// Sale windows open now, by Postgres's clock (starts_at <= now() <
// ends_at), with their presale codes.
func TestOpenWindowsForReleases(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 1)
	if _, err := tx.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code) VALUES
		($1, $2, now() - interval '1 hour', now() + interval '1 hour', 'SECRET'),
		($1, $2, now() - interval '2 hours', now() - interval '1 hour', 'OLD'),
		($1, $2, now() + interval '1 hour', now() + interval '2 hours', 'LATER')`, f.releaseID, f.eventID); err != nil {
		t.Fatal(err)
	}
	windows, err := q.OpenWindowsForReleases(ctx, []int64{f.releaseID})
	if err != nil || len(windows) != 2 {
		t.Fatalf("open windows = %+v, %v; want the public one and SECRET", windows, err)
	}
	codes := map[string]bool{}
	for _, w := range windows {
		code := "<public>"
		if w.PresaleCode != nil {
			code = *w.PresaleCode
		}
		codes[code] = true
	}
	if !codes["<public>"] || !codes["SECRET"] {
		t.Errorf("codes %v, want the public window and SECRET", codes)
	}
}

// The expiry worker's queries: due holds oldest first, after a cursor (the
// last hold listed: it and those before it are left out), and the wait until
// the next expiry (negative once one is due), by Postgres's clock. Other
// tests' and the dev database's holds may be active too, and this test
// must not lock them (found in review, 2026-12-01: tests touching other
// packages' rows hang each other), so it checks its own holds and bounds.
func TestExpiryQueries(t *testing.T) {
	tx := testTx(t)
	q := db.New(tx)
	ctx := context.Background()
	f := createHoldFixture(t, tx, 1)
	other := createHoldFixture(t, tx, 1)
	ann, bob := createTestUser(t, q, "ann").UserID, createTestUser(t, q, "bob").UserID

	createHold(t, q, ann, f.eventID, 90*time.Second)
	next, err := q.NextHoldExpiry(ctx, 120_000)
	if err != nil || next > 90_000 {
		t.Errorf("NextHoldExpiry = %d ms, %v; want a hold due within 90 s", next, err)
	}

	older := createHold(t, q, bob, f.eventID, -2*time.Minute)
	newer := createHold(t, q, ann, other.eventID, -time.Minute)
	list := func(after db.ListExpiredHoldsRow, batch int32) []db.ListExpiredHoldsRow {
		t.Helper()
		due, err := q.ListExpiredHolds(ctx, db.ListExpiredHoldsParams{GraceMs: 120_000, AfterExpiresAt: after.ExpiresAt, AfterHoldID: after.HoldID, BatchSize: batch})
		if err != nil {
			t.Fatal(err)
		}
		return due
	}
	ours := func(due []db.ListExpiredHoldsRow) []int64 {
		var ids []int64
		for _, h := range due {
			if h.HoldID == older || h.HoldID == newer {
				ids = append(ids, h.HoldID)
			}
		}
		return ids
	}
	due := list(db.ListExpiredHoldsRow{}, 1000)
	if got := ours(due); !slices.Equal(got, []int64{older, newer}) {
		t.Errorf("our due holds = %v; want [%d %d], oldest first", got, older, newer)
	}
	if one := list(db.ListExpiredHoldsRow{}, 1); len(one) != 1 {
		t.Errorf("ListExpiredHolds with a batch of 1 = %v; want one hold", one)
	}
	at := slices.IndexFunc(due, func(h db.ListExpiredHoldsRow) bool { return h.HoldID == older })
	if got := ours(list(due[at], 1000)); !slices.Equal(got, []int64{newer}) {
		t.Errorf("our due holds after the older one = %v; want [%d]", got, newer)
	}
	if next, err := q.NextHoldExpiry(ctx, 120_000); err != nil || next > -115_000 {
		t.Errorf("NextHoldExpiry with a hold 2 minutes due = %d ms, %v; want -115 s or less", next, err)
	}
}

// RACE 1: two fans, one seat. Ann's claim holds the ticket's lock; Bob's
// claim waits for it, then finds the ticket held and claims nothing.
// Exactly one wins (docs/api-design.md "Step 4 design" 4.4).
func TestTwoFansOneSeat(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedHoldFixture(t, pool, 1)
	ann, bob := fixtureUser(t, db.New(pool), f, "ann"), fixtureUser(t, db.New(pool), f, "bob")

	annTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer annTx.Rollback(ctx)
	annQ := db.New(annTx)
	annHold := createHold(t, annQ, ann, f.eventID, 10*time.Minute)
	if rows, err := annQ.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: f.tickets, ReleaseIds: inRelease(f.releaseID, f.tickets), HoldID: annHold}); err != nil || len(rows) != 1 {
		t.Fatalf("Ann's claim = %d rows, %v; want 1", len(rows), err)
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var pid int32
	if err := conn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	bobTx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer bobTx.Rollback(ctx)
	bobQ := db.New(bobTx)
	bobHold := createHold(t, bobQ, bob, f.eventID, 10*time.Minute)
	type result struct {
		rows int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		rows, err := bobQ.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: f.tickets, ReleaseIds: inRelease(f.releaseID, f.tickets), HoldID: bobHold})
		done <- result{len(rows), err}
	}()
	waitBlocked(t, pool, pid)
	if err := annTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.rows != 0 {
		t.Errorf("Bob's claim after Ann's commit = %d rows, %v; want 0 (the seat is Ann's)", r.rows, r.err)
	}
}

// RACE 1, many at once: ten fans claim the same seat at the same moment,
// each in their own transaction; exactly one claims it.
func TestManyFansOneSeat(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedHoldFixture(t, pool, 1)
	const fans = 10
	var users []int64
	for i := range fans {
		users = append(users, fixtureUser(t, db.New(pool), f, "fan"+strconv.Itoa(i)))
	}
	var wg sync.WaitGroup
	won := make(chan int64, fans)
	start := make(chan struct{})
	for _, user := range users {
		wg.Go(func() {
			<-start
			err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				q := db.New(tx)
				h, err := q.CreateHold(ctx, db.CreateHoldParams{UserID: user, EventID: f.eventID, DurationMs: 600_000})
				if err != nil {
					return err
				}
				rows, err := q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: f.tickets, ReleaseIds: inRelease(f.releaseID, f.tickets), HoldID: h.HoldID})
				if err != nil {
					return err
				}
				if len(rows) != len(f.tickets) {
					return errLost // all-or-nothing: roll back
				}
				won <- user
				return nil
			})
			if err != nil && !errors.Is(err, errLost) {
				t.Errorf("fan %d: %v", user, err)
			}
		})
	}
	close(start)
	wg.Wait()
	close(won)
	if n := len(won); n != 1 {
		t.Errorf("%d fans got the seat, want exactly 1", n)
	}
	var holders int
	if err := pool.QueryRow(ctx, `SELECT count(DISTINCT hold_id) FROM tickets WHERE event_id = $1 AND ticket_status = 'held'`,
		f.eventID).Scan(&holders); err != nil || holders != 1 {
		t.Errorf("%d holds own the seat, %v; want 1", holders, err)
	}
}

var errLost = errors.New("lost the claim")

// RACE 2: two POSTs from the same fan for the same event. The unique
// active-hold index lets one hold exist: the second insert waits for the
// first transaction, then fails with a unique violation (answered 409
// hold_exists).
func TestTwoHoldsFromOneFan(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedHoldFixture(t, pool, 1)
	fan := fixtureUser(t, db.New(pool), f, "double")

	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(ctx)
	createHold(t, db.New(first), fan, f.eventID, 10*time.Minute)

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var pid int32
	if err := conn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := db.New(conn).CreateHold(ctx, db.CreateHoldParams{UserID: fan, EventID: f.eventID, DurationMs: 600_000})
		done <- err
	}()
	waitBlocked(t, pool, pid)
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code, constraint := pgCode(<-done); code != "23505" || constraint != "holds_one_active_per_user_event_idx" {
		t.Errorf("the second hold: code %q on %q; want a unique violation on holds_one_active_per_user_event_idx", code, constraint)
	}
}

// RACE: LockTickets in overlapping transactions, each asking for its
// tickets in a different order, half of them forced onto the index (ID
// order) and half onto a table scan (storage order, the first three
// tickets stored last): every one finishes, because the query sorts
// before it locks. LockTickets locks tickets whatever their status, so
// it alone decides the order. Without its ORDER BY, the two plans lock
// in different orders and deadlock.
func TestLockTicketsDoesNotDeadlock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedHoldFixture(t, pool, 6)
	tk := f.tickets
	if _, err := pool.Exec(ctx, "UPDATE tickets SET updated_at = now() WHERE ticket_id = ANY ($1)", tk[:3]); err != nil {
		t.Fatal(err)
	}
	orders := [][]int64{
		{tk[5], tk[0], tk[3]},
		{tk[3], tk[5], tk[1]},
		{tk[1], tk[2], tk[4], tk[5]},
		{tk[4], tk[3], tk[0]},
		{tk[2], tk[0], tk[5], tk[3]},
		{tk[0], tk[1]},
	}
	for round := range 15 {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, ids := range orders {
			wg.Go(func() {
				<-start
				err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
					plan := "SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off" // the index, in ID order
					if i%2 == 1 {
						plan = "SET LOCAL enable_indexscan = off; SET LOCAL enable_bitmapscan = off" // the table
					}
					if _, err := tx.Exec(ctx, plan); err != nil {
						return err
					}
					locked, err := db.New(tx).LockTickets(ctx, db.LockTicketsParams{EventID: f.eventID, TicketIds: ids})
					if err != nil {
						return err
					}
					if len(locked) != len(ids) || !slices.IsSorted(locked) {
						t.Errorf("round %d, lock %d: locked %v; want all of %v, sorted", round, i, locked, ids)
					}
					time.Sleep(time.Millisecond) // keep the locks a moment, so they overlap
					return errLost
				})
				if !errors.Is(err, errLost) {
					t.Errorf("round %d, lock %d: %v; want it to finish (no deadlock)", round, i, err)
				}
			})
		}
		close(start)
		wg.Wait()
	}
}

// RACE 5: overlapping multi-seat claims, each asking for its seats in a
// different order, all finish: every claim locks its tickets sorted by
// ID, so no two can wait on each other in a cycle (a deadlock would fail
// one with 40P01).
//
// Without the ORDER BY, Postgres would lock in its plan's order. That is
// only dangerous when two claims get different plans (the planner picks
// per query, by the array's size and the table's statistics), so the test
// forces two: half the claims scan the index (ID order), half the table
// (index and bitmap scans off), whose tickets are first stored out of ID
// order (updating a row writes its new version after the others). Removing
// the ORDER BY then fails the test, like locking in a random order does.
func TestOverlappingClaimsDoNotDeadlock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedHoldFixture(t, pool, 6)
	tk := f.tickets
	// Store the first three tickets after the others.
	if _, err := pool.Exec(ctx, "UPDATE tickets SET updated_at = now() WHERE ticket_id = ANY ($1)", tk[:3]); err != nil {
		t.Fatal(err)
	}
	orders := [][]int64{
		{tk[5], tk[0], tk[3]},
		{tk[3], tk[5], tk[1]},
		{tk[1], tk[2], tk[4], tk[5]},
		{tk[4], tk[3], tk[0]},
		{tk[2], tk[0], tk[5], tk[3]},
		{tk[0], tk[1]},
	}
	var users []int64
	for i := range orders {
		users = append(users, fixtureUser(t, db.New(pool), f, "overlap"+strconv.Itoa(i)))
	}
	for round := range 15 {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, ids := range orders {
			wg.Go(func() {
				<-start
				err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
					plan := "SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off" // the index, in ID order
					if i%2 == 1 {
						plan = "SET LOCAL enable_indexscan = off; SET LOCAL enable_bitmapscan = off" // the table
					}
					if _, err := tx.Exec(ctx, plan); err != nil {
						return err
					}
					q := db.New(tx)
					h, err := q.CreateHold(ctx, db.CreateHoldParams{UserID: users[i], EventID: f.eventID, DurationMs: 600_000})
					if err != nil {
						return err
					}
					if _, err := q.ClaimTickets(ctx, db.ClaimTicketsParams{EventID: f.eventID, TicketIds: ids, ReleaseIds: inRelease(f.releaseID, ids), HoldID: h.HoldID}); err != nil {
						return err
					}
					time.Sleep(time.Millisecond) // keep the locks a moment, so claims overlap
					return errLost               // roll back: every round starts from free seats
				})
				if !errors.Is(err, errLost) {
					t.Errorf("round %d, claim %d: %v; want it to finish (no deadlock)", round, i, err)
				}
			})
		}
		close(start)
		wg.Wait()
	}
}

// waitBlocked waits until the backend pid is waiting for a lock.
func waitBlocked(t *testing.T, pool *pgxpool.Pool, pid int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		err := pool.QueryRow(context.Background(),
			"SELECT coalesce(wait_event_type = 'Lock', false) FROM pg_stat_activity WHERE pid = $1", pid).Scan(&waiting)
		if err != nil {
			t.Fatalf("pg_stat_activity: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the statement didn't wait for the lock within 5s")
}

// testTx is a transaction on the test database, rolled back when the test
// ends.
func testTx(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := testPool(t).Begin(context.Background())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}
