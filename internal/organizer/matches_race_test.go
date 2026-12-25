package organizer

import (
	"testing"
	"time"
)

// committedMatchWorld is a matchWorld whose rows are committed, for tests
// running two sessions at once; its cleanup removes the teams and the
// second subcategory (the event world's removes the rest).
func committedMatchWorld(t *testing.T) (*matchWorld, Conn) {
	t.Helper()
	ew, pool := committedEventWorld(t)
	w := setUpMatchWorld(t, pool, ew)
	t.Cleanup(func() { // runs before the event world's cleanup
		teams := []int64{w.teamA, w.teamB, w.teamC, w.teamX}
		for _, q := range []string{
			`DELETE FROM event_matches WHERE team1_id = ANY ($1) OR team2_id = ANY ($1)`,
			`DELETE FROM teams WHERE team_id = ANY ($1)`,
		} {
			if _, err := pool.Exec(ctx, q, teams); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
		_, _ = pool.Exec(ctx, `DELETE FROM organizations WHERE org_id = $1`, w.otherOrg)
		var otherCategory int64
		if err := pool.QueryRow(ctx, `SELECT category_id FROM subcategories WHERE subcategory_id = $1`, w.otherSubcat).Scan(&otherCategory); err != nil {
			t.Errorf("cleanup: %v", err)
			return
		}
		deleteCategory(t, pool, otherCategory)
	})
	return w, pool
}

// Two adds at once with a team in common at overlapping times: the second
// waits on the event's lock, then sees the first → 409 team_busy (G3 is
// exact).
func TestAddMatchesAtOnce(t *testing.T) {
	w, pool := committedMatchWorld(t)
	second := NewEvents(NewRepository(pool), nil, time.Now) // no hooks
	done := make(chan error, 1)
	w.events.hooks = eventHooks{afterMatchLock: func() {
		go func() {
			_, err := second.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamC, w.teamA, 30, 90))
			done <- err
		}()
		waitForLockWait(t, pool, "%FROM%events%FOR NO KEY UPDATE%", done)
	}}
	if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60)); err != nil {
		t.Fatalf("first: %v", err)
	}
	w.events.hooks = eventHooks{}
	if err := <-done; code(err) != "team_busy" {
		t.Errorf("second: err = %v, want team_busy", err)
	}
}

// A match add and an event PATCH moving the end earlier, in both orders:
// never a match outside the event's times (D9 both ways).
func TestAddMatchRacingEventTimes(t *testing.T) {
	t.Run("the PATCH first", func(t *testing.T) {
		w, pool := committedMatchWorld(t)
		adder := NewEvents(NewRepository(pool), nil, time.Now)
		done := make(chan error, 1)
		w.events.hooks = eventHooks{afterEventLock: func() {
			go func() {
				_, err := adder.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 90, 150))
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%events%FOR NO KEY UPDATE%", done)
		}}
		if _, err := w.events.Update(ctx, w.orgID, w.userID, w.event.ID, EventPatch{EndsAt: new(w.start.Add(2 * time.Hour))}); err != nil {
			t.Fatalf("PATCH: %v", err)
		}
		w.events.hooks = eventHooks{}
		if err := <-done; fieldsOf(t, err)["ends_at"] == "" {
			t.Errorf("add after the new end: err = %v, want a problem on ends_at", err)
		}
	})
	t.Run("the add first", func(t *testing.T) {
		w, pool := committedMatchWorld(t)
		patcher := NewEvents(NewRepository(pool), nil, time.Now)
		done := make(chan error, 1)
		w.events.hooks = eventHooks{afterMatchLock: func() {
			go func() {
				_, err := patcher.Update(ctx, w.orgID, w.userID, w.event.ID, EventPatch{EndsAt: new(w.start.Add(2 * time.Hour))})
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%events%FOR UPDATE%", done)
		}}
		if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 90, 150)); err != nil {
			t.Fatalf("add: %v", err)
		}
		w.events.hooks = eventHooks{}
		if err := <-done; code(err) != "matches_outside_event" {
			t.Errorf("PATCH after the add: err = %v, want matches_outside_event", err)
		}
	})
}

// A match add and a subcategory change (G1): the change waits for the add,
// then sees the match → 409 event_has_matches.
func TestAddMatchRacingSubcategoryChange(t *testing.T) {
	w, pool := committedMatchWorld(t)
	patcher := NewEvents(NewRepository(pool), nil, time.Now)
	done := make(chan error, 1)
	w.events.hooks = eventHooks{afterMatchLock: func() {
		go func() {
			_, err := patcher.Update(ctx, w.orgID, w.userID, w.event.ID, EventPatch{SubcategoryID: new(w.otherSubcat)})
			done <- err
		}()
		waitForLockWait(t, pool, "%FROM%events%FOR UPDATE%", done)
	}}
	if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60)); err != nil {
		t.Fatalf("add: %v", err)
	}
	w.events.hooks = eventHooks{}
	if err := <-done; code(err) != "event_has_matches" {
		t.Errorf("subcategory change after the add: err = %v, want event_has_matches", err)
	}
}

// A match change holds the event FOR NO KEY UPDATE, which a fan's claim
// (FOR KEY SHARE) doesn't wait for.
func TestMatchLockDoesNotBlockClaims(t *testing.T) {
	w, _ := committedMatchWorld(t)
	var claimErr error
	w.events.hooks = eventHooks{afterMatchLock: func() {
		claim, err := testPool(t).Begin(ctx)
		if err != nil {
			claimErr = err
			return
		}
		defer func() { _ = claim.Rollback(ctx) }()
		if _, err := claim.Exec(ctx, `SET LOCAL lock_timeout = '1s'`); err != nil {
			claimErr = err
			return
		}
		_, claimErr = claim.Exec(ctx, `SELECT 1 FROM events WHERE event_id = $1 FOR KEY SHARE`, w.event.ID)
	}}
	if _, err := w.events.AddMatch(ctx, w.orgID, w.userID, w.event.ID, w.match(w.teamA, w.teamB, 0, 60)); err != nil {
		t.Fatalf("add: %v", err)
	}
	w.events.hooks = eventHooks{}
	if claimErr != nil {
		t.Errorf("a claim's FOR KEY SHARE during a match add: %v", claimErr)
	}
}
