package organizer

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
)

// Checks made after a lock judge time by Postgres's clock once the lock is
// held (build step 6 fixes, item 3): now() is the transaction's start,
// before any wait, so a change that waited past an event's start would
// still see it ahead. Each test takes the event's row FOR UPDATE in
// another transaction first, starts the change, and only once the change
// is seen waiting sets the moment that matters from clock_timestamp() (so
// it falls after the change's transaction began), then lets the lock go
// after that moment.

// eventBlocker holds an event's row FOR UPDATE in a transaction of its own.
type eventBlocker struct {
	t  *testing.T
	tx pgx.Tx
}

// blockEvent takes the event's row FOR UPDATE; the transaction is rolled
// back when the test ends if it wasn't committed.
func blockEvent(t *testing.T, eventID int64) *eventBlocker {
	t.Helper()
	tx, err := testPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	execSQL(t, tx, `SELECT 1 FROM events WHERE event_id = $1 FOR UPDATE`, eventID)
	return &eventBlocker{t: t, tx: tx}
}

// set runs a statement in the blocker's transaction (it holds the event's
// lock, so it can change the event's row).
func (b *eventBlocker) set(sql string, args ...any) {
	b.t.Helper()
	execSQL(b.t, b.tx, sql, args...)
}

// commitAfter waits, then commits (the waiting change goes on) and returns
// Postgres's clock just before the commit.
func (b *eventBlocker) commitAfter(wait time.Duration) time.Time {
	b.t.Helper()
	time.Sleep(wait)
	var at time.Time
	if err := b.tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
		b.t.Fatal(err)
	}
	if err := b.tx.Commit(ctx); err != nil {
		b.t.Fatal(err)
	}
	return at
}

// A match added to a published event that starts while the add waits for
// the event's lock: refused as started (G4).
func TestMatchClockIsReadAfterTheLock(t *testing.T) {
	w, pool := committedMatchWorld(t)
	execSQL(t, pool, `UPDATE events SET event_status = 'published', starts_at = now() + interval '1 hour',
		ends_at = now() + interval '3 hours' WHERE event_id = $1`, w.event.ID)
	b := blockEvent(t, w.event.ID)
	done := make(chan error, 1)
	go func() {
		_, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, MatchInput{Team1ID: w.teamA, Team2ID: w.teamB,
			StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(2 * time.Hour)})
		done <- err
	}()
	waitForLockWait(t, pool, "%FROM%events%FOR NO KEY UPDATE%", done)
	b.set(`UPDATE events SET starts_at = clock_timestamp() + interval '300 milliseconds' WHERE event_id = $1`, w.event.ID)
	b.commitAfter(800 * time.Millisecond)
	if err := <-done; code(err) != "event_already_started" {
		t.Errorf("err = %v, want event_already_started (the event started during the wait)", err)
	}
}

// A publish of a draft that starts while the publish waits for the event's
// lock: refused as started (6.8 P2).
func TestPublishClockIsReadAfterTheLock(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	w.events.WithPublishing(&spyLayoutCache{}, w.seatCache, 2*time.Minute)
	eventID, _, _ := w.onSale(t, pool, "Clock "+tag(), 1)
	b := blockEvent(t, eventID)
	done := make(chan error, 1)
	go func() {
		_, err := w.events.Publish(ctx, w.orgID, w.userID, eventID)
		done <- err
	}()
	waitForLockWait(t, pool, "%FROM%events%FOR UPDATE%", done)
	b.set(`UPDATE events SET starts_at = clock_timestamp() + interval '300 milliseconds' WHERE event_id = $1`, eventID)
	b.commitAfter(800 * time.Millisecond)
	if err := <-done; code(err) != "event_already_started" {
		t.Errorf("err = %v, want event_already_started (the event started during the wait)", err)
	}
	if s := eventStatus(t, pool, eventID); s != "draft" {
		t.Errorf("status = %s, want draft", s)
	}
}

// A publish whose only window ends while the publish waits for the event's
// lock: nothing is on sale any more (6.8 P2, D14; the window check on the
// same clock).
func TestPublishWindowClockIsReadAfterTheLock(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	w.events.WithPublishing(&spyLayoutCache{}, w.seatCache, 2*time.Minute)
	eventID, _, _ := w.onSale(t, pool, "Clock "+tag(), 1)
	b := blockEvent(t, eventID)
	done := make(chan error, 1)
	go func() {
		_, err := w.events.Publish(ctx, w.orgID, w.userID, eventID)
		done <- err
	}()
	waitForLockWait(t, pool, "%FROM%events%FOR UPDATE%", done)
	b.set(`UPDATE release_windows SET ends_at = clock_timestamp() + interval '300 milliseconds' WHERE event_id = $1`, eventID)
	b.commitAfter(800 * time.Millisecond)
	if err := <-done; code(err) != "nothing_on_sale" {
		t.Errorf("err = %v, want nothing_on_sale (the window ended during the wait)", err)
	}
	if s := eventStatus(t, pool, eventID); s != "draft" {
		t.Errorf("status = %s, want draft", s)
	}
}

// A window opened now (no starts_at) while its add waited for the event's
// lock opens when it is inserted, not when its transaction began.
func TestWindowOpensWhenInserted(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	eventID := w.draft(t, "Clock "+tag())
	releaseID := w.release(t, eventID, "Floor")
	b := blockEvent(t, eventID)
	done := make(chan error, 1)
	var added ReleaseWindow
	go func() {
		var err error
		added, err = w.releases.AddWindow(ctx, w.orgID, w.userID, releaseID, window(nil), auth.RoleManager)
		done <- err
	}()
	waitForLockWait(t, pool, "%FROM%events%FOR SHARE%", done)
	released := b.commitAfter(500 * time.Millisecond)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if added.StartsAt.Before(released) {
		t.Errorf("starts_at = %v, before the lock was let go (%v)", added.StartsAt, released)
	}
}

// A window sent with only ends_at, whose end passes while the add waits
// for the event's lock: the insert's CHECK (ends_at > starts_at, the start
// being the insert's time) refuses it → 400 "must be in the future" on
// ends_at, never a 500 (second round of build step 6's fixes, item 6).
func TestWindowEndPassingDuringTheWait(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	eventID := w.draft(t, "Clock "+tag())
	releaseID := w.release(t, eventID, "Floor")
	b := blockEvent(t, eventID)
	end := time.Now().Add(400 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		_, err := w.releases.AddWindow(ctx, w.orgID, w.userID, releaseID, WindowInput{EndsAt: end}, auth.RoleManager)
		done <- err
	}()
	waitForLockWait(t, pool, "%FROM%events%FOR SHARE%", done)
	// Let the lock go only once Postgres's clock (not the test's) is past
	// the end.
	for deadline := time.Now().Add(5 * time.Second); ; {
		var past bool
		if err := b.tx.QueryRow(ctx, `SELECT clock_timestamp() > $1`, end).Scan(&past); err != nil {
			t.Fatal(err)
		}
		if past {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Postgres's clock never passed the window's end")
		}
		time.Sleep(50 * time.Millisecond)
	}
	b.commitAfter(0)
	if got := fieldsOf(t, <-done)["ends_at"]; got != "must be in the future" {
		t.Errorf("ends_at problem %q, want must be in the future", got)
	}
}
