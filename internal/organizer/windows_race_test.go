package organizer

import (
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
)

// Window changes under real concurrency (6.8, 5a): each race on committed
// data, in both orders where there are two.

// W5: two adds at 19 windows; the release's FOR NO KEY UPDATE makes them
// run one after the other, so exactly one gets the 20th.
func TestWindowCapRace(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	ev := w.draft(t, "Nearly full")
	rel := w.release(t, ev, "Floor")
	if _, err := pool.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at)
		SELECT $1, $2, now(), now() + interval '1 day' FROM generate_series(1, 19)`, rel, ev); err != nil {
		t.Fatal(err)
	}
	second := NewReleases(NewRepository(pool), nil, nil)
	done := make(chan error, 1)
	w.releases.setHooks(releaseHooks{afterWindowLock: func() {
		go func() {
			_, err := second.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager)
			done <- err
		}()
		waitForLockWait(t, pool, "%FROM%releases%FOR NO KEY UPDATE%", done)
	}})
	if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := <-done; code(err) != "too_many_windows" {
		t.Errorf("second: err = %v, want too_many_windows", err)
	}
	if n := windowCount(t, pool, rel); n != maxReleaseWindows {
		t.Errorf("windows = %d, want %d", n, maxReleaseWindows)
	}
}

// W1/W3: a window add racing an event PATCH that moves the event's end
// before the window's end. Whichever locks the event first wins; the
// other is refused, so no window ever ends after its event.
func TestWindowAddRacingEventEnd(t *testing.T) {
	t.Run("window first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Window first"))
		if err != nil {
			t.Fatal(err)
		}
		rel := w.release(t, e.ID, "Floor")
		in := window(nil)
		in.EndsAt = e.EndsAt.Add(-time.Hour)
		done := make(chan error, 1)
		w.releases.setHooks(releaseHooks{afterWindowLock: func() {
			go func() {
				_, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(e.EndsAt.Add(-2 * time.Hour))})
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%events%FOR UPDATE%", done)
		}})
		if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, in, auth.RoleManager); err != nil {
			t.Fatalf("add: %v", err)
		}
		if err := <-done; code(err) != "windows_outside_event" {
			t.Errorf("the event PATCH after the window: err = %v, want windows_outside_event", err)
		}
	})
	t.Run("event first", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		e, err := w.events.Create(ctx, w.orgID, w.userID, w.input("Event first"))
		if err != nil {
			t.Fatal(err)
		}
		rel := w.release(t, e.ID, "Floor")
		in := window(nil)
		in.EndsAt = e.EndsAt.Add(-time.Hour)
		done := make(chan error, 1)
		w.events.hooks = eventHooks{afterEventLock: func() {
			go func() {
				_, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, in, auth.RoleManager)
				done <- err
			}()
			waitForLockWait(t, pool, "%FROM%events%FOR SHARE%", done)
		}}
		if _, err := w.events.Update(ctx, w.orgID, w.userID, e.ID, EventPatch{EndsAt: new(e.EndsAt.Add(-2 * time.Hour))}); err != nil {
			t.Fatalf("event PATCH: %v", err)
		}
		if f := fieldsOf(t, <-done); f["ends_at"] == "" {
			t.Errorf("the window after the event PATCH: fields = %v, want ends_at refused", f)
		}
		if n := windowCount(t, pool, rel); n != 0 {
			t.Errorf("windows = %d, want 0", n)
		}
	})
}

// D13 under concurrency: a code another release is adding at the same
// moment. The exclusion constraint waits for the other insert, then
// refuses it if that one commits.
func TestPresaleCodeRace(t *testing.T) {
	for _, commit := range []bool{true, false} {
		name := map[bool]string{true: "the other commits", false: "the other rolls back"}[commit]
		t.Run(name, func(t *testing.T) {
			w, pool := committedReleaseWorld(t)
			ev := w.draft(t, "Code race")
			r1, r2 := w.release(t, ev, "One"), w.release(t, ev, "Two")
			other, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Rollback(ctx) }()
			if _, err := other.Exec(ctx, `INSERT INTO release_windows (release_id, event_id, starts_at, ends_at, presale_code)
				VALUES ($1, $2, now(), now() + interval '1 day', 'RACE')`, r1, ev); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := w.releases.AddWindow(ctx, w.orgID, w.userID, r2, window(strp("race")), auth.RoleManager)
				done <- err
			}()
			waitForLockWait(t, pool, "%INSERT INTO%release_windows%", done)
			if commit {
				err = other.Commit(ctx)
			} else {
				err = other.Rollback(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			err = <-done
			if commit && code(err) != "presale_code_taken" {
				t.Errorf("after the other's commit: err = %v, want presale_code_taken", err)
			}
			if !commit && err != nil {
				t.Errorf("after the other's rollback: %v", err)
			}
		})
	}
}

// A release deleted between the unlocked lookup and its lock: the add
// answers 404 release_not_found, the delete of one of its windows 404
// window_not_found, never a 500.
func TestWindowReleaseDeletedMeanwhile(t *testing.T) {
	t.Run("add", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev := w.draft(t, "Gone")
		rel := w.release(t, ev, "Floor")
		deleter := NewReleases(NewRepository(pool), nil, nil)
		w.releases.setHooks(releaseHooks{afterWindowEventLock: func() {
			if err := deleter.Delete(ctx, w.orgID, rel); err != nil {
				t.Errorf("delete the release: %v", err)
			}
		}})
		if _, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager); code(err) != "release_not_found" {
			t.Errorf("add after the release's delete: err = %v, want release_not_found", err)
		}
	})
	t.Run("delete", func(t *testing.T) {
		w, pool := committedReleaseWorld(t)
		ev := w.draft(t, "Gone")
		rel := w.release(t, ev, "Floor")
		win, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager)
		if err != nil {
			t.Fatal(err)
		}
		deleter := NewReleases(NewRepository(pool), nil, nil)
		w.releases.setHooks(releaseHooks{afterWindowEventLock: func() {
			if err := deleter.Delete(ctx, w.orgID, rel); err != nil {
				t.Errorf("delete the release: %v", err)
			}
		}})
		if err := w.releases.DeleteWindow(ctx, w.orgID, win.ID); code(err) != "window_not_found" {
			t.Errorf("window delete after the release's delete: err = %v, want window_not_found", err)
		}
	})
}

// Two deletes of one window at once: the release's lock makes them run one
// after the other; one 204, the other 404.
func TestWindowDeletedTwiceAtOnce(t *testing.T) {
	w, pool := committedReleaseWorld(t)
	ev := w.draft(t, "Twice")
	rel := w.release(t, ev, "Floor")
	win, err := w.releases.AddWindow(ctx, w.orgID, w.userID, rel, window(nil), auth.RoleManager)
	if err != nil {
		t.Fatal(err)
	}
	second := NewReleases(NewRepository(pool), nil, nil)
	done := make(chan error, 1)
	w.releases.setHooks(releaseHooks{afterWindowLock: func() {
		go func() { done <- second.DeleteWindow(ctx, w.orgID, win.ID) }()
		waitForLockWait(t, pool, "%FROM%releases%FOR NO KEY UPDATE%", done)
	}})
	if err := w.releases.DeleteWindow(ctx, w.orgID, win.ID); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := <-done; code(err) != "window_not_found" {
		t.Errorf("second: err = %v, want window_not_found", err)
	}
}
