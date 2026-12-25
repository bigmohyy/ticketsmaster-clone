package organizer

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// The lock order of 6.7 (event → layout → release → tickets by ID) under
// real concurrency: each race runs in both orders on committed data, and
// whichever side locks first wins while the other answers a clean 404 or
// 409, never a deadlock or a 500.

// committedReleaseWorld is a releaseWorld on committed data, removed when
// the test ends: holds, then the fans startFanClaim made, then the
// world's own rows.
func committedReleaseWorld(t *testing.T) (*releaseWorld, Conn) {
	t.Helper()
	ew, pool := committedEventWorld(t)
	w := &releaseWorld{eventWorld: ew, seatCache: &spySeatCache{}, fans: &fanList{}}
	w.releases = NewReleases(NewRepository(pool), w.eventCache, w.seatCache)
	t.Cleanup(func() { // runs before the world's own cleanup, after every fan claim's
		for _, q := range []string{
			`DELETE FROM tickets WHERE event_id IN (SELECT event_id FROM events WHERE org_id = $1)`,
			`DELETE FROM holds WHERE event_id IN (SELECT event_id FROM events WHERE org_id = $1)`,
		} {
			if _, err := pool.Exec(ctx, q, w.orgID); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
		if _, err := pool.Exec(ctx, `DELETE FROM users WHERE user_id = ANY ($1)`, w.fans.all()); err != nil {
			t.Errorf("cleanup fans: %v", err)
		}
	})
	return w, pool
}

// fanList is the fans a test's claims made, for the cleanup.
type fanList struct {
	mu  sync.Mutex
	ids []int64
}

func (f *fanList) add(id int64) { f.mu.Lock(); f.ids = append(f.ids, id); f.mu.Unlock() }

func (f *fanList) all() []int64 { f.mu.Lock(); defer f.mu.Unlock(); return append([]int64{}, f.ids...) }

// fanClaim is a fan's claim of one ticket in its own transaction, as
// POST /holds makes it (the hold, then ClaimTickets), left open until
// finish.
type fanClaim struct {
	tx     Conn
	finish func(commit bool)
	n      int
	err    error
}

func startFanClaim(t *testing.T, w *releaseWorld, eventID int64, ticketIDs []int64, releaseID int64) *fanClaim {
	t.Helper()
	tx, err := testPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fan, _ := user(t, tx, "fan")
	w.fans.add(fan) // deleted after the holds, if the claim commits
	hold := insertID(t, tx, `INSERT INTO holds (user_id, event_id, expires_at) VALUES ($1, $2, now() + interval '10 minutes') RETURNING hold_id`, fan, eventID)
	c := &fanClaim{tx: tx}
	var once sync.Once
	c.finish = func(commit bool) {
		once.Do(func() {
			if commit {
				if err := tx.Commit(ctx); err != nil {
					t.Errorf("fan commit: %v", err)
				}
				return
			}
			_ = tx.Rollback(ctx)
		})
	}
	t.Cleanup(func() { c.finish(false) })
	releases := make([]int64, len(ticketIDs))
	for i := range releases {
		releases[i] = releaseID
	}
	rows, err := db.New(tx).ClaimTickets(ctx, db.ClaimTicketsParams{HoldID: hold, EventID: eventID, TicketIds: ticketIDs, ReleaseIds: releases})
	c.n, c.err = len(rows), err
	return c
}

// raceEvent is a draft on layout A with two releases, the layout's seats
// and a ticket of release one on the first seat.
func raceEvent(t *testing.T, w *releaseWorld) (eventID, r1, r2 int64, seats []int64, ticketID int64) {
	t.Helper()
	eventID = w.draft(t, "Race")
	r1, r2 = w.release(t, eventID, "One"), w.release(t, eventID, "Two")
	seats, _ = layoutSeats(t, testPool(t), w.layoutA)
	if _, err := w.releases.Assign(ctx, w.orgID, r1, Assignment{SeatIDs: seats[:1]}); err != nil {
		t.Fatal(err)
	}
	return eventID, r1, r2, seats, ticketOf(t, testPool(t), eventID, seats[0])
}

// Item 1: an assignment to a release racing its delete.
func TestAssignRacingReleaseDelete(t *testing.T) {
	t.Run("assignment first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev, r1, _, seats, _ := raceEvent(t, w)
		deleter := NewReleases(NewRepository(pool), nil, nil)
		done := make(chan error, 1)
		w.releases.setHooks(releaseHooks{afterReleaseLock: func() {
			go func() { done <- deleter.Delete(ctx, w.orgID, r1) }()
			waitForLockWait(t, pool, "%FROM%releases%FOR UPDATE%", done)
		}})
		if _, err := w.releases.Assign(ctx, w.orgID, r1, Assignment{SeatIDs: seats[1:3]}); err != nil {
			t.Fatalf("assign: %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("delete after the assignment: %v", err)
		}
		if n := len(seatReleases(t, pool, ev)); n != 0 {
			t.Errorf("%d tickets left; the delete takes the assigned ones too", n)
		}
	})
	t.Run("delete first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		_, r1, _, seats, _ := raceEvent(t, w)
		assigner := NewReleases(NewRepository(pool), nil, nil)
		done := make(chan error, 1)
		w.releases.setHooks(releaseHooks{afterReleaseLock: func() {
			go func() {
				_, err := assigner.Assign(ctx, w.orgID, r1, Assignment{SeatIDs: seats[1:3]})
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%releases%FOR SHARE%", done)
		}})
		if err := w.releases.Delete(ctx, w.orgID, r1); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if err := <-done; code(err) != "release_not_found" {
			t.Errorf("assign after the delete: err = %v, want release_not_found", err)
		}
	})
}

// Item 2: two assignments of the same new seats, given in opposite order:
// the second waits on the first's insert of the lowest seat, then runs
// again and moves them; never a deadlock.
func TestAssignOverlappingNewSeats(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	ev := w.draft(t, "Overlap")
	r1, r2 := w.release(t, ev, "One"), w.release(t, ev, "Two")
	seats, _ := layoutSeats(t, pool, w.layoutA)
	reversed := slices.Clone(seats)
	slices.Reverse(reversed)

	second := NewReleases(NewRepository(pool), nil, nil)
	var mu sync.Mutex
	var retries []error
	onRetry := func(err error) { mu.Lock(); retries = append(retries, err); mu.Unlock() }
	second.setHooks(releaseHooks{onRetry: onRetry})
	done := make(chan error, 1)
	var res2 AssignmentResult
	w.releases.setHooks(releaseHooks{onRetry: onRetry, afterInsert: func() {
		go func() {
			var err error
			res2, err = second.Assign(ctx, w.orgID, r2, Assignment{SeatIDs: reversed})
			done <- err
		}()
		waitForLockWait(t, pool, "%INSERT%INTO%tickets%", done)
	}})
	res1, err := w.releases.Assign(ctx, w.orgID, r1, Assignment{SeatIDs: seats})
	if err != nil || res1.Created != len(seats) {
		t.Fatalf("first: %+v, %v", res1, err)
	}
	if err := <-done; err != nil || res2 != (AssignmentResult{Moved: len(seats)}) {
		t.Fatalf("second: %+v, %v", res2, err)
	}
	if len(retries) != 1 || !errors.Is(retries[0], errSeatsTakenMeanwhile) {
		t.Errorf("retries = %v, want one for the seats taken meanwhile (no deadlock)", retries)
	}
	for seat, rel := range seatReleases(t, pool, ev) {
		if rel != r2 {
			t.Errorf("seat %d in release %d, want %d", seat, rel, r2)
		}
	}
}

// An assignment racing a fan's hold on one of its tickets.
func TestAssignRacingAHold(t *testing.T) {
	t.Run("hold first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev, r1, r2, seats, ticket := raceEvent(t, w)
		fan := startFanClaim(t, w, ev, []int64{ticket}, r1) // claimed, not committed
		if fan.err != nil || fan.n != 1 {
			t.Fatalf("fan claim: %d, %v", fan.n, fan.err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := w.releases.Assign(ctx, w.orgID, r2, Assignment{SeatIDs: seats[:2]})
			done <- err
		}()
		waitForLockWait(t, pool, "%FROM%tickets%FOR UPDATE%", done)
		fan.finish(true)
		if err := <-done; code(err) != "tickets_held_or_sold" {
			t.Errorf("assign after the hold: err = %v", err)
		}
	})
	t.Run("assignment first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev, r1, r2, seats, ticket := raceEvent(t, w)
		claimed := make(chan *fanClaim, 1)
		w.releases.setHooks(releaseHooks{afterTicketLock: func() {
			go func() { claimed <- startFanClaim(t, w, ev, []int64{ticket}, r1) }()
			waitForLockWait(t, pool, "%locked AS MATERIALIZED%", nil)
		}})
		if _, err := w.releases.Assign(ctx, w.orgID, r2, Assignment{SeatIDs: seats[:2]}); err != nil {
			t.Fatalf("assign: %v", err)
		}
		fan := <-claimed
		if fan.err != nil || fan.n != 0 {
			t.Errorf("the fan's claim after the move: %d claimed, %v; want 0 (the ticket moved release)", fan.n, fan.err)
		}
	})
}

// A delete racing a fan's hold on one of the release's tickets.
func TestDeleteRacingAHold(t *testing.T) {
	t.Run("hold first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev, r1, _, _, ticket := raceEvent(t, w)
		fan := startFanClaim(t, w, ev, []int64{ticket}, r1)
		if fan.err != nil || fan.n != 1 {
			t.Fatalf("fan claim: %d, %v", fan.n, fan.err)
		}
		done := make(chan error, 1)
		go func() { done <- w.releases.Delete(ctx, w.orgID, r1) }()
		waitForLockWait(t, pool, "%FROM%tickets%FOR UPDATE%", done)
		fan.finish(true)
		if err := <-done; code(err) != "tickets_held_or_sold" {
			t.Errorf("delete after the hold: err = %v", err)
		}
	})
	t.Run("delete first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev, r1, _, _, ticket := raceEvent(t, w)
		claimed := make(chan *fanClaim, 1)
		w.releases.setHooks(releaseHooks{afterTicketLock: func() {
			go func() { claimed <- startFanClaim(t, w, ev, []int64{ticket}, r1) }()
			waitForLockWait(t, pool, "%locked AS MATERIALIZED%", nil)
		}})
		if err := w.releases.Delete(ctx, w.orgID, r1); err != nil {
			t.Fatalf("delete: %v", err)
		}
		fan := <-claimed
		if fan.err != nil || fan.n != 0 {
			t.Errorf("the fan's claim after the delete: %d claimed, %v; want 0", fan.n, fan.err)
		}
	})
}

// An assignment racing a replacement of the layout's seats (open-items:
// "Seat assignment locks the layout's row first").
func TestAssignRacingLayoutReplace(t *testing.T) {
	t.Run("replacement first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev := w.draft(t, "Replaced")
		rel := w.release(t, ev, "One")
		seats, _ := layoutSeats(t, pool, w.layoutA)
		done := make(chan error, 1)
		w.layouts.hooks = layoutHooks{afterTicketCheck: func() {
			go func() {
				_, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SeatIDs: seats[:2]})
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%layouts%FOR SHARE%", done)
		}}
		if _, err := w.layouts.ReplaceSections(ctx, w.orgID, w.userID, w.layoutA, smallLayout("A").Sections); err != nil {
			t.Fatalf("replace: %v", err)
		}
		if err := <-done; code(err) != "seat_not_found" {
			t.Errorf("assign after the replacement: err = %v, want seat_not_found (the old seats are gone)", err)
		}
	})
	t.Run("assignment first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev := w.draft(t, "Assigned")
		rel := w.release(t, ev, "One")
		seats, _ := layoutSeats(t, pool, w.layoutA)
		replacer := NewLayouts(NewRepository(pool), catalog.NewRepository(pool), nil)
		done := make(chan error, 1)
		w.releases.setHooks(releaseHooks{afterReleaseLock: func() {
			go func() {
				_, err := replacer.ReplaceSections(ctx, w.orgID, w.userID, w.layoutA, smallLayout("A").Sections)
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%layouts%FOR UPDATE%", done)
		}})
		if _, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SeatIDs: seats[:2]}); err != nil {
			t.Fatalf("assign: %v", err)
		}
		if err := <-done; code(err) != "layout_has_tickets" {
			t.Errorf("replace after the assignment: err = %v, want layout_has_tickets", err)
		}
	})
}

// An assignment racing the event's move to another layout (open-items:
// "Ticket assignment locks the event's row").
func TestAssignRacingEventLayoutChange(t *testing.T) {
	t.Run("layout change first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev := w.draft(t, "Moving")
		rel := w.release(t, ev, "One")
		seats, _ := layoutSeats(t, pool, w.layoutA)
		done := make(chan error, 1)
		w.events.hooks = eventHooks{afterEventLock: func() {
			go func() {
				_, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SeatIDs: seats[:2]})
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%events%FOR SHARE%", done)
		}}
		if _, err := w.events.Update(ctx, w.orgID, w.userID, ev, EventPatch{LayoutID: new(w.layoutB)}); err != nil {
			t.Fatalf("layout change: %v", err)
		}
		if err := <-done; code(err) != "seat_not_found" {
			t.Errorf("assign after the move: err = %v, want seat_not_found (layout A's seats)", err)
		}
	})
	t.Run("assignment first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev := w.draft(t, "Staying")
		rel := w.release(t, ev, "One")
		seats, _ := layoutSeats(t, pool, w.layoutA)
		mover := NewEvents(NewRepository(pool), nil, time.Now)
		done := make(chan error, 1)
		w.releases.setHooks(releaseHooks{afterReleaseLock: func() {
			go func() {
				_, err := mover.Update(ctx, w.orgID, w.userID, ev, EventPatch{LayoutID: new(w.layoutB)})
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%events%FOR UPDATE%", done)
		}})
		if _, err := w.releases.Assign(ctx, w.orgID, rel, Assignment{SeatIDs: seats[:2]}); err != nil {
			t.Fatalf("assign: %v", err)
		}
		if err := <-done; code(err) != "event_has_tickets" {
			t.Errorf("layout change after the assignment: err = %v, want event_has_tickets", err)
		}
	})
}

// Item 5: how long a fan's claim waits while an assignment moves 20,000
// tickets. The worst case is a fan asking for a ticket just after the
// assignment locked it: the fan waits for the rest of the lock phase, the
// move and the commit. Measured as the lock phase (from the release's lock
// to every ticket locked, which also covers the counts and the seat read:
// an overestimate) plus the wait of a fan asking for the lowest ticket the
// moment every ticket is locked.
func TestAssignmentLockTiming(t *testing.T) {
	if raceEnabled {
		t.Skip("timings mean nothing under -race")
	}
	w, pool := committedReleaseWorld(t)
	big, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, LayoutInput{Name: "Arena", ImagePath: "x.png",
		Sections: []SectionInput{{Name: "Bowl", Rows: rowsOf(20, 1000)}}})
	if err != nil {
		t.Fatal(err)
	}
	in := w.input("Arena night")
	in.LayoutID = big.ID
	e, err := w.events.Create(ctx, w.orgID, w.userID, in)
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := w.release(t, e.ID, "One"), w.release(t, e.ID, "Two")
	var section int64
	if err := pool.QueryRow(ctx, `SELECT section_id FROM sections WHERE layout_id = $1`, big.ID).Scan(&section); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	res, err := w.releases.Assign(ctx, w.orgID, r1, Assignment{SectionIDs: []int64{section}})
	created := time.Since(start)
	if err != nil || res.Created != 20_000 {
		t.Fatalf("create 20,000: %+v, %v", res, err)
	}
	var lowest int64
	if err := pool.QueryRow(ctx, `SELECT min(ticket_id) FROM tickets WHERE event_id = $1`, e.ID).Scan(&lowest); err != nil {
		t.Fatal(err)
	}
	var fanWait time.Duration
	var lockStart, locked time.Time
	fanDone := make(chan error, 1)
	w.releases.setHooks(releaseHooks{
		afterReleaseLock: func() { lockStart = time.Now() },
		afterTicketLock: func() {
			locked = time.Now()
			go func() {
				began := time.Now()
				tx, err := pool.Begin(ctx)
				if err == nil {
					_, err = tx.Exec(ctx, `SELECT ticket_id FROM tickets WHERE ticket_id = $1 FOR UPDATE`, lowest)
					fanWait = time.Since(began)
					_ = tx.Rollback(ctx)
				}
				fanDone <- err
			}()
			waitForLockWait(t, pool, "%WHERE ticket_id = $1 FOR UPDATE%", nil)
		},
	})
	start = time.Now()
	res, err = w.releases.Assign(ctx, w.orgID, r2, Assignment{SectionIDs: []int64{section}})
	moved := time.Since(start)
	if err != nil || res.Moved != 20_000 {
		t.Fatalf("move 20,000: %+v, %v", res, err)
	}
	if err := <-fanDone; err != nil {
		t.Fatal(err)
	}
	lockPhase := locked.Sub(lockStart)
	worst := lockPhase + fanWait
	t.Logf("20,000 seats: create %v, move %v (lock phase %v); a fan asking once every ticket was locked waited %v; worst case about %v",
		created, moved, lockPhase, fanWait, worst)
	fanWait = worst
	if fanWait > 5*time.Second {
		t.Errorf("the fan waited %v, over half of REQUEST_TIMEOUT", fanWait)
	}
}

// Item 2 without hooks: two assignments of the same 2,000 new seats, given
// in opposite orders, started together, ten rounds. Their inserts run at
// the same time and would meet in the middle without one insert order;
// with it, the second only ever waits for the first, then runs again
// (seats taken meanwhile). Postgres never picks a deadlock victim.
func TestAssignOppositeOrdersStress(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	big, err := w.layouts.Create(ctx, w.orgID, w.userID, w.venueID, LayoutInput{Name: "Stress", ImagePath: "x.png",
		Sections: []SectionInput{{Name: "Bowl", Rows: rowsOf(2, 1000)}}})
	if err != nil {
		t.Fatal(err)
	}
	seats, _ := layoutSeats(t, pool, big.ID)
	reversed := slices.Clone(seats)
	slices.Reverse(reversed)
	var mu sync.Mutex
	var deadlocks int
	onRetry := func(err error) {
		if pgCode(err) == pgDeadlock {
			mu.Lock()
			deadlocks++
			mu.Unlock()
		}
	}
	a := NewReleases(NewRepository(pool), nil, nil)
	b := NewReleases(NewRepository(pool), nil, nil)
	a.setHooks(releaseHooks{onRetry: onRetry})
	b.setHooks(releaseHooks{onRetry: onRetry})
	for round := range 10 {
		in := w.input("Stress " + tag())
		in.LayoutID = big.ID
		e, err := w.events.Create(ctx, w.orgID, w.userID, in)
		if err != nil {
			t.Fatal(err)
		}
		r1, r2 := w.release(t, e.ID, "One"), w.release(t, e.ID, "Two")
		start := make(chan struct{})
		errs := make(chan error, 2)
		go func() { <-start; _, err := a.Assign(ctx, w.orgID, r1, Assignment{SeatIDs: seats}); errs <- err }()
		go func() { <-start; _, err := b.Assign(ctx, w.orgID, r2, Assignment{SeatIDs: reversed}); errs <- err }()
		close(start)
		for range 2 {
			if err := <-errs; err != nil {
				t.Errorf("round %d: %v", round, err)
			}
		}
		if n := len(seatReleases(t, pool, e.ID)); n != len(seats) {
			t.Errorf("round %d: %d tickets, want %d", round, n, len(seats))
		}
	}
	if deadlocks > 0 {
		t.Errorf("%d deadlocks; one insert order makes them impossible", deadlocks)
	}
}

// Call 1: a type change racing a sale in progress. The webhook's
// transaction has turned a held ticket sold but not committed; the type
// change waits on that ticket (FOR SHARE), then refuses.
func TestTypeChangeRacingASale(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	ev, r1, _, _, ticket := raceEvent(t, w)
	fan := startFanClaim(t, w, ev, []int64{ticket}, r1)
	if fan.err != nil || fan.n != 1 {
		t.Fatalf("fan claim: %d, %v", fan.n, fan.err)
	}
	fan.finish(true) // held, committed
	sale, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sale.Rollback(ctx) }()
	if _, err := sale.Exec(ctx, `UPDATE tickets SET ticket_status = 'sold', owner_id = (SELECT user_id FROM holds WHERE hold_id = tickets.hold_id),
		barcode = $2, hold_id = NULL, held_price = NULL WHERE ticket_id = $1`, ticket, "S"+tag()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.releases.Update(ctx, w.orgID, w.userID, r1, ReleasePatch{Type: strp("vip")}, auth.RoleManager)
		done <- err
	}()
	waitForLockWait(t, pool, "%FROM%tickets%FOR UPDATE%", done)
	if err := sale.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; code(err) != "release_type_locked" {
		t.Errorf("type change after the sale: err = %v, want release_type_locked", err)
	}
}

// A fan's claim (available → held) racing a type change (D12): every
// ticket of the release is locked before the check, so either the claim
// commits first and the change is refused, or the change commits first
// and the claim holds after it, under the new type.
func TestTypeChangeRacingAClaim(t *testing.T) {
	t.Run("claim first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev, r1, _, _, ticket := raceEvent(t, w)
		fan := startFanClaim(t, w, ev, []int64{ticket}, r1)
		if fan.err != nil || fan.n != 1 {
			t.Fatalf("fan claim: %d, %v", fan.n, fan.err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := w.releases.Update(ctx, w.orgID, w.userID, r1, ReleasePatch{Type: strp("vip")}, auth.RoleManager)
			done <- err
		}()
		waitForLockWait(t, pool, "%FROM%tickets%FOR UPDATE%", done)
		fan.finish(true)
		if err := <-done; code(err) != "release_type_locked" {
			t.Errorf("type change after the claim: err = %v, want release_type_locked", err)
		}
		var typ string
		if err := pool.QueryRow(ctx, `SELECT release_type FROM releases WHERE release_id = $1`, r1).Scan(&typ); err != nil || typ != "standard" {
			t.Errorf("release_type = %q (%v), want standard", typ, err)
		}
	})
	t.Run("type change first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev, r1, _, _, ticket := raceEvent(t, w)
		claimed := make(chan *fanClaim, 1)
		w.releases.setHooks(releaseHooks{afterTicketLock: func() {
			go func() { claimed <- startFanClaim(t, w, ev, []int64{ticket}, r1) }()
			waitForLockWait(t, pool, "%locked AS MATERIALIZED%", nil)
		}})
		if _, err := w.releases.Update(ctx, w.orgID, w.userID, r1, ReleasePatch{Type: strp("vip")}, auth.RoleManager); err != nil {
			t.Fatalf("type change: %v", err)
		}
		fan := <-claimed
		if fan.err != nil || fan.n != 1 {
			t.Fatalf("the claim after the change: %d claimed, %v; want 1", fan.n, fan.err)
		}
		fan.finish(true)
		var typ, status string
		if err := pool.QueryRow(ctx, `SELECT r.release_type, t.ticket_status FROM tickets t JOIN releases r USING (release_id) WHERE t.ticket_id = $1`, ticket).
			Scan(&typ, &status); err != nil || typ != "vip" || status != "held" {
			t.Errorf("after both: release_type %q, ticket %q (%v); want vip, held", typ, status, err)
		}
	})
}

// Call 5: two creates at 99 releases; the event's lock makes them run one
// after the other, so exactly one gets the 100th.
func TestCreateReleaseAtTheCap(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	ev := w.draft(t, "Nearly full")
	if _, err := pool.Exec(ctx, `INSERT INTO releases (event_id, release_name, price) SELECT $1, 'R' || n, 1 FROM generate_series(1, 99) n`, ev); err != nil {
		t.Fatal(err)
	}
	second := NewReleases(NewRepository(pool), nil, nil)
	done := make(chan error, 1)
	w.releases.setHooks(releaseHooks{afterCreateLock: func() {
		go func() {
			_, err := second.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: "Second", PriceCents: 100}, auth.RoleManager)
			done <- err
		}()
		waitForLockWait(t, pool, "%FROM%events%FOR NO KEY UPDATE%", done)
	}})
	if _, err := w.releases.Create(ctx, w.orgID, w.userID, ev, ReleaseInput{Name: "First", PriceCents: 100}, auth.RoleManager); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := <-done; code(err) != "too_many_releases" {
		t.Errorf("second: err = %v, want too_many_releases", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM releases WHERE event_id = $1`, ev).Scan(&n); err != nil || n != 100 {
		t.Errorf("releases = %d (%v), want 100", n, err)
	}
}

// A fan claiming several tickets at once (all or nothing) against an
// assignment moving them and a delete removing them, in both orders.
func TestRacingAFanClaimingSeveral(t *testing.T) {
	setup := func(t *testing.T) (*releaseWorld, Conn, int64, int64, int64, []int64, []int64) {
		w, pool := committedReleaseWorld(t)
		ev := w.draft(t, "Several")
		r1, r2 := w.release(t, ev, "One"), w.release(t, ev, "Two")
		seats, _ := layoutSeats(t, pool, w.layoutA)
		if _, err := w.releases.Assign(ctx, w.orgID, r1, Assignment{SeatIDs: seats[:3]}); err != nil {
			t.Fatal(err)
		}
		var tickets []int64
		for _, s := range seats[:3] {
			tickets = append(tickets, ticketOf(t, pool, ev, s))
		}
		return w, pool, ev, r1, r2, seats[:3], tickets
	}
	for _, op := range []string{"assign", "delete"} {
		act := func(w *releaseWorld, r *Releases, r1, r2 int64, seats []int64) error {
			if op == "assign" {
				_, err := r.Assign(ctx, w.orgID, r2, Assignment{SeatIDs: seats})
				return err
			}
			return r.Delete(ctx, w.orgID, r1)
		}
		t.Run(op+", fan first", func(t *testing.T) {
			w, pool, ev, r1, r2, seats, tickets := setup(t)
			fan := startFanClaim(t, w, ev, tickets, r1)
			if fan.err != nil || fan.n != 3 {
				t.Fatalf("fan claim: %d, %v", fan.n, fan.err)
			}
			done := make(chan error, 1)
			go func() { done <- act(w, w.releases, r1, r2, seats) }()
			waitForLockWait(t, pool, "%FROM%tickets%FOR UPDATE%", done)
			fan.finish(true)
			err := <-done
			if code(err) != "tickets_held_or_sold" || !slices.Equal(anyInt64s(detailsOf(err)["ticket_ids"]), tickets) {
				t.Errorf("after the fan: err = %v, details %v", err, detailsOf(err))
			}
		})
		t.Run(op+", organizer first", func(t *testing.T) {
			w, pool, ev, r1, r2, seats, tickets := setup(t)
			claimed := make(chan *fanClaim, 1)
			w.releases.setHooks(releaseHooks{afterTicketLock: func() {
				go func() { claimed <- startFanClaim(t, w, ev, tickets, r1) }()
				waitForLockWait(t, pool, "%locked AS MATERIALIZED%", nil)
			}})
			if err := act(w, w.releases, r1, r2, seats); err != nil {
				t.Fatalf("%s: %v", op, err)
			}
			if fan := <-claimed; fan.err != nil || fan.n != 0 {
				t.Errorf("the fan's claim afterwards: %d claimed, %v; want 0 (all or nothing)", fan.n, fan.err)
			}
		})
	}
}

// RACE (F2 and L2 together): a release PATCH raising its per_fan_limit to 3
// against an event PATCH lowering ticket_limit from 4 to 2. Release PATCH
// holds the event FOR SHARE, event PATCH takes it FOR UPDATE: whichever
// locks first wins, and the other sees what it committed. Never a release
// limit above the event's.
func TestReleaseLimitRacingTicketLimit(t *testing.T) {
	for _, releaseFirst := range []bool{true, false} {
		name := map[bool]string{true: "release first", false: "event first"}[releaseFirst]
		t.Run(name, func(t *testing.T) {
			w, pool := committedReleaseWorld(t)
			ev := w.draft(t, "Race "+tag())
			rel := w.release(t, ev, "Floor")
			second := NewEvents(NewRepository(pool), nil, time.Now)
			secondReleases := NewReleases(NewRepository(pool), nil, nil)
			other := make(chan error, 1)
			var err error
			if releaseFirst {
				w.releases.setHooks(releaseHooks{afterReleaseLock: func() {
					go func() {
						_, err := second.Update(ctx, w.orgID, w.userID, ev, EventPatch{TicketLimit: new(2)})
						other <- err
					}()
					waitForLockWait(t, pool, "%FROM%events%FOR UPDATE%", other)
				}})
				_, err = w.releases.Update(ctx, w.orgID, w.userID, rel, ReleasePatch{PerFanLimit: &PerFanLimitChange{To: new(3)}}, auth.RoleManager)
				w.releases.setHooks(releaseHooks{})
				if err != nil {
					t.Fatalf("release PATCH: %v", err)
				}
				if e, _ := apperr.As(<-other); e == nil || e.Code != "release_limits_above_ticket_limit" {
					t.Errorf("event PATCH after it: %v, want release_limits_above_ticket_limit", e)
				}
			} else {
				w.events.hooks = eventHooks{afterEventLock: func() {
					go func() {
						_, err := secondReleases.Update(ctx, w.orgID, w.userID, rel, ReleasePatch{PerFanLimit: &PerFanLimitChange{To: new(3)}}, auth.RoleManager)
						other <- err
					}()
					waitForLockWait(t, pool, "%name: LockOrgEventShare %", other)
				}}
				_, err = w.events.Update(ctx, w.orgID, w.userID, ev, EventPatch{TicketLimit: new(2)})
				w.events.hooks = eventHooks{}
				if err != nil {
					t.Fatalf("event PATCH: %v", err)
				}
				if e, _ := apperr.As(<-other); e == nil || e.Kind != apperr.KindInvalid || e.Fields["per_fan_limit"] != "must be at most the event's ticket limit (2)" {
					t.Errorf("release PATCH after it: %+v, want 400 at most 2", e)
				}
			}
			var limit *int
			var ticketLimit int
			if err := pool.QueryRow(ctx, `SELECT r.per_fan_limit, e.ticket_limit FROM releases r JOIN events e USING (event_id) WHERE r.release_id = $1`, rel).Scan(&limit, &ticketLimit); err != nil {
				t.Fatal(err)
			}
			if limit != nil && *limit > ticketLimit {
				t.Errorf("per_fan_limit %d above ticket_limit %d", *limit, ticketLimit)
			}
		})
	}
}
