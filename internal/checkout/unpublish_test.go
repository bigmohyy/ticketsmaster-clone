package checkout

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// RACE: a PATCH that has locked the event (FOR KEY SHARE) and is about to
// lock its hold, against an unpublish (the event FOR UPDATE, then the
// holds through ReleaseEventHolds, as the organizer's Unpublish does). The
// unpublish waits for the PATCH's event lock; the PATCH takes its hold and
// commits; the unpublish then releases the hold. No deadlock, not even one
// the retry would hide (the warnings are counted). Had PATCH locked the
// hold first, the unpublish would hold the event and wait for the hold
// while the PATCH waited for the event: a deadlock (5b review, item 5).
func TestPatchAndAnUnpublishNeverDeadlock(t *testing.T) {
	pool := testPool(t)
	f := committedFixture(t, pool, 2)
	s := newTestService(t, pool)
	retries := countDeadlockRetries(t)
	fan := f.user(t, pool, "fan")
	id := rawHold(t, pool, fan, f.eventID, testDuration, f.tickets[0])
	ctx := context.Background()

	unpublished := make(chan error, 1)
	var once sync.Once
	s.setHooks(testHooks{betweenPatchLocks: func() {
		once.Do(func() {
			go func() {
				unpublished <- database.WithTx(ctx, pool, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `/* test unpublish */ SELECT 1 FROM events WHERE event_id = $1 FOR UPDATE`, f.eventID); err != nil {
						return err
					}
					_, err := ReleaseEventHolds(ctx, tx, f.eventID, time.Minute)
					return err
				})
			}()
			waitForUnpublishLockWait(t, pool, unpublished)
		})
	}})
	_, err := s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: id, Add: f.tickets[1:2]})
	s.setHooks(testHooks{})
	if err != nil {
		t.Fatalf("PATCH: %v", err)
	}
	if err := <-unpublished; err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	if n := retries.Load(); n != 0 {
		t.Errorf("%d deadlock retries, want none", n)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT hold_status FROM holds WHERE hold_id = $1`, id).Scan(&status); err != nil || status != "released" {
		t.Errorf("the hold is %q (%v), want released by the unpublish after the PATCH", status, err)
	}
}

// waitForUnpublishLockWait waits until the test's unpublish is blocked on a
// lock: its event lock (the PATCH holds the event) or its holds' lock (it
// would be, were the PATCH holding the hold).
func waitForUnpublishLockWait(t *testing.T, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND (query LIKE '/* test unpublish */%' OR query LIKE '-- name: LockActiveEventHolds :%')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("the unpublish finished (err = %v) instead of waiting", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the unpublish never waited on a lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
