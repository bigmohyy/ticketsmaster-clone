package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/jobs"
)

// pastExpiry puts a hold a second past its expiry, by Postgres's clock.
func pastExpiry(t *testing.T, conn Conn, holdID int64) {
	t.Helper()
	exec(t, conn, `UPDATE holds SET expires_at = now() - interval '1 second' WHERE hold_id = $1`, holdID)
}

// The worker expires every hold past its expiry, listing in batches until
// a short one (5 due holds, batches of 2): each ended as expired with
// ended_at, its tickets free again, its sections cleared after its commit.
// A hold not yet due is left alone. (The run happens in the test's
// transaction, so it may also expire other due holds of the database,
// rolled back with it: the counts are at least the test's.)
func TestExpirerExpiresDueHolds(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 6)
	s := newTestService(t, tx)
	var due []int64
	for i := range 6 {
		h, err := s.CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "fan"+itoa(int64(i))), EventID: f.eventID, TicketIDs: f.tickets[i : i+1]})
		if err != nil {
			t.Fatal(err)
		}
		if i < 5 {
			pastExpiry(t, tx, h.ID)
			due = append(due, h.ID)
		} else {
			defer func(id int64) {
				if st, _ := holdStatus(t, tx, id); st != statusActive {
					t.Errorf("the hold not yet due is %s; want active", st)
				}
			}(h.ID)
		}
	}
	seats := &fakeSeatCache{}
	e := mustExpirer(NewRepository(tx), seats)
	e.batchSize = 2

	result, err := e.ExpireDue(ctx)
	if err != nil || result.Expired < 5 || result.Tickets < 5 || result.Failed != 0 {
		t.Fatalf("ExpireDue: %+v, %v; want at least 5 expired, 5 tickets, none failed", result, err)
	}
	for i, id := range due {
		if st, ended := holdStatus(t, tx, id); st != statusExpired || !ended {
			t.Errorf("due hold %d: %s, ended_at set %v; want expired with ended_at", i+1, st, ended)
		}
		if status, hold := ticketState(t, tx, f.tickets[i]); status != "available" || hold != nil {
			t.Errorf("ticket of due hold %d: %s, hold %v; want available, none", i+1, status, hold)
		}
	}
	cleared := 0
	for _, c := range seats.take() {
		if c.eventID == f.eventID {
			cleared++
		}
	}
	if cleared != 5 {
		t.Errorf("%d clears for the event; want 5, one per expired hold", cleared)
	}
	if again, err := e.ExpireDue(ctx); err != nil || again.Expired != 0 {
		t.Errorf("a second run: %+v, %v; want nothing left", again, err)
	}
}

// A listed hold is re-checked under its lock: one ended since (released,
// converted) or no longer past its expiry (extended: a payment) is left as
// it is, and counted as nothing.
func TestExpirerRechecksUnderTheLock(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 2)
	s := newTestService(t, tx)
	fan := f.user(t, tx, "fan")
	released, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:1]})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseHold(ctx, fan, released.ID); err != nil {
		t.Fatal(err)
	}
	extended, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[1:]})
	if err != nil {
		t.Fatal(err)
	}
	seats := &fakeSeatCache{}
	e := mustExpirer(NewRepository(tx), seats)

	for name, id := range map[string]int64{"released": released.ID, "not past its expiry": extended.ID} {
		freed, expired, err := e.expire(ctx, id)
		if err != nil || expired || freed != 0 {
			t.Errorf("%s: %d freed, expired %v, %v; want left alone", name, freed, expired, err)
		}
	}
	if st, _ := holdStatus(t, tx, released.ID); st != statusReleased {
		t.Errorf("released hold is %s; want released", st)
	}
	if st, _ := holdStatus(t, tx, extended.ID); st != statusActive {
		t.Errorf("extended hold is %s; want active", st)
	}
	if got := seats.take(); len(got) != 0 {
		t.Errorf("cleared %v; want nothing", got)
	}
}

// A hold another transaction has locked (a PATCH, a DELETE, a payment) is
// skipped, never waited for (NOWAIT, decided 2026-12-10, replacing SKIP
// LOCKED): counted in Skipped, the other due holds expired at once, the
// run ends without an error, and the next run, once the lock is gone,
// expires it. The run's lock timeout is 20 s here, so a run that waited
// for the hold's row would take that long: it must take under 10 s (a
// bound of 400 ms against the real 500 ms failed on a machine running the
// whole suite, the flaky tests' round, 2026-12-29). Batches of 1: the
// locked hold, the oldest, isn't listed again in the run (it would come
// back first forever).
func TestExpirerSkipsALockedHold(t *testing.T) {
	for _, batch := range []int32{1, 2} {
		t.Run(fmt.Sprintf("batches of %d", batch), func(t *testing.T) {
			pool := testPool(t)
			ctx := context.Background()
			f := committedFixture(t, pool, 3)
			holds := dueHolds(t, pool, f, 3)
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(ctx) }()
			exec(t, blocker, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE`, holds[0])

			tx := testTx(t) // the expiry rolls back with it; the fixture's cleanup runs after
			e := mustExpirer(NewRepository(tx), nil)
			e.batchSize = batch
			e.lockTimeout = 20 * time.Second
			runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			start := time.Now()
			result, err := e.ExpireDue(runCtx)
			if took := time.Since(start); err != nil || result.Failed != 0 || result.Skipped < 1 || took > 10*time.Second {
				t.Fatalf("ExpireDue with a locked hold: %+v, %v, after %s; want it skipped, no error, no waiting", result, err, took)
			}
			if st, _ := holdStatus(t, tx, holds[0]); st != statusActive {
				t.Errorf("the locked hold is %s; want still active", st)
			}
			for i, id := range holds[1:] {
				if st, _ := holdStatus(t, tx, id); st != statusExpired {
					t.Errorf("due hold %d is %s; want expired", i+2, st)
				}
			}

			_ = blocker.Rollback(ctx)
			if _, err := e.ExpireDue(runCtx); err != nil {
				t.Fatal(err)
			}
			if st, _ := holdStatus(t, tx, holds[0]); st != statusExpired {
				t.Errorf("the hold once unlocked is %s; want expired by the next run", st)
			}
		})
	}
}

// A hold whose tickets another transaction keeps locked past the lock
// timeout (500 ms in production, 200 ms here) is skipped until the next run,
// not a failure (decided 2026-12-08): no error, counted in Skipped, and
// the other due holds are expired.
func TestExpirerSkipsAHoldPastTheLockTimeout(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	holds := dueHolds(t, pool, f, 2)
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	exec(t, blocker, `SELECT 1 FROM tickets WHERE ticket_id = $1 FOR UPDATE`, f.tickets[0])

	tx := testTx(t)
	e := mustExpirer(NewRepository(tx), nil)
	e.lockTimeout = 200 * time.Millisecond
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start := time.Now()
	result, err := e.ExpireDue(runCtx)
	if took := time.Since(start); err != nil || result.Skipped != 1 || result.Failed != 0 || took > 2*time.Second {
		t.Fatalf("ExpireDue: %+v, %v, after %s; want one skipped after the lock timeout, no error", result, err, took)
	}
	if st, _ := holdStatus(t, tx, holds[0]); st != statusActive {
		t.Errorf("the skipped hold is %s; want still active", st)
	}
	if st, _ := holdStatus(t, tx, holds[1]); st != statusExpired {
		t.Errorf("the other due hold is %s; want expired", st)
	}
	if expiryLockTimeout != 500*time.Millisecond || mustExpirer(NewRepository(tx), nil).lockTimeout != expiryLockTimeout {
		t.Errorf("lock timeout %s; want the decided 500 ms", expiryLockTimeout)
	}
}

// A hold skipped run after run (its tickets, or its own row, locked by a
// stuck transaction) is reported once, by the ExpirySkipWarnAfter-th run in
// a row that skipped it, in Stuck (decided 2026-12-08; the row since NOWAIT,
// 2026-12-10: with SKIP LOCKED a locked row was never reported); and
// forgotten once a run expires it.
func TestExpirerReportsAHoldSkippedRunAfterRun(t *testing.T) {
	for _, locked := range []string{"its tickets", "its row"} {
		t.Run(locked, func(t *testing.T) {
			testHoldSkippedRunAfterRun(t, locked == "its row")
		})
	}
}

func testHoldSkippedRunAfterRun(t *testing.T, lockRow bool) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 1)
	holds := dueHolds(t, pool, f, 1)
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if lockRow {
		exec(t, blocker, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE`, holds[0])
	} else {
		exec(t, blocker, `SELECT 1 FROM tickets WHERE ticket_id = $1 FOR UPDATE`, f.tickets[0])
	}

	tx := testTx(t)
	e := mustExpirer(NewRepository(tx), nil)
	e.lockTimeout = 20 * time.Millisecond
	for run := 1; run <= ExpirySkipWarnAfter+1; run++ {
		result, err := e.ExpireDue(ctx)
		if err != nil || result.Skipped < 1 {
			t.Fatalf("run %d: %+v, %v; want the hold skipped", run, result, err)
		}
		reported := slices.Contains(result.Stuck, holds[0])
		if want := run == ExpirySkipWarnAfter; reported != want {
			t.Errorf("run %d: Stuck %v; want the hold reported %v (once, by run %d)", run, result.Stuck, want, ExpirySkipWarnAfter)
		}
	}
	_ = blocker.Rollback(ctx)
	if result, err := e.ExpireDue(ctx); err != nil || len(result.Stuck) != 0 {
		t.Fatalf("the run once unlocked: %+v, %v", result, err)
	}
	if st, _ := holdStatus(t, tx, holds[0]); st != statusExpired {
		t.Errorf("the hold once unlocked is %s; want expired", st)
	}
	if _, kept := e.skips[holds[0]]; kept {
		t.Error("the expired hold's skip count is still kept")
	}
}

// A run that stops early keeps the skip counts of the holds it didn't
// reach; one that listed every due hold forgets those it didn't skip.
func TestExpirerSkipCountsAcrossRuns(t *testing.T) {
	tx := testTx(t)
	e := mustExpirer(NewRepository(tx), nil)
	e.skips = map[int64]int{-1: 3}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.ExpireDue(gone); err == nil {
		t.Fatal("a cancelled run: no error")
	}
	if e.skips[-1] != 3 {
		t.Errorf("after a stopped run: %v; want the count kept", e.skips)
	}
	if _, err := e.ExpireDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.skips) != 0 {
		t.Errorf("after a complete run: %v; want the counts of holds it didn't skip forgotten", e.skips)
	}
}

// A hold a run tried and didn't skip loses its skip count even when that
// run then stops (decided 2026-12-10, after review): 4 runs skip it (its
// ticket locked), the 5th finds it extended (a payment) and is stopped at
// the next hold, then it is due again and skipped once: its first skip of a
// new series, not the 5th in a row, so it isn't reported as stuck.
func TestExpirerTriedHoldEndsItsSkipSeries(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	x := dueHolds(t, pool, f, 1)[0]
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	exec(t, blocker, `SELECT 1 FROM tickets WHERE ticket_id = $1 FOR UPDATE`, f.tickets[0])

	tx := testTx(t)
	e := mustExpirer(NewRepository(tx), nil)
	e.lockTimeout = 20 * time.Millisecond
	e.batchSize = 1
	for run := 1; run < ExpirySkipWarnAfter; run++ {
		if result, err := e.ExpireDue(ctx); err != nil || result.Skipped < 1 || len(result.Stuck) != 0 {
			t.Fatalf("run %d: %+v, %v; want the hold skipped, nothing stuck", run, result, err)
		}
	}
	if e.skips[x] != ExpirySkipWarnAfter-1 {
		t.Fatalf("after %d skips: count %d", ExpirySkipWarnAfter-1, e.skips[x])
	}

	// A second due hold, listed after x, at which the run is stopped.
	y, err := newTestService(t, pool).CreateHold(ctx, CreateHoldInput{UserID: f.user(t, pool, "late"), EventID: f.eventID, TicketIDs: f.tickets[1:2]})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `UPDATE holds SET expires_at = (SELECT expires_at FROM holds WHERE hold_id = $2) + interval '1 second' WHERE hold_id = $1`, y.ID, x)
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	e.beforeExpire = func(id int64) {
		switch id {
		case x: // listed while due, extended before its lock
			exec(t, pool, `UPDATE holds SET expires_at = now() + interval '1 hour' WHERE hold_id = $1`, x)
		case y.ID:
			stop()
		}
	}
	if result, err := e.ExpireDue(runCtx); !errors.Is(err, context.Canceled) || result.Skipped != 0 {
		t.Fatalf("the stopped run: %+v, %v; want x found extended, the run stopped at y", result, err)
	}
	e.beforeExpire = nil
	if n, kept := e.skips[x]; kept {
		t.Errorf("after the stopped run that tried it: count %d kept; want dropped", n)
	}

	exec(t, pool, `UPDATE holds SET expires_at = now() - interval '1 hour' WHERE hold_id = $1`, x)
	result, err := e.ExpireDue(ctx)
	if err != nil || result.Skipped < 1 {
		t.Fatalf("the run after: %+v, %v; want x skipped", result, err)
	}
	if slices.Contains(result.Stuck, x) || e.skips[x] != 1 {
		t.Errorf("the run after: Stuck %v, count %d; want not stuck, count 1", result.Stuck, e.skips[x])
	}
}

// A run stopped while trying a hold (the shutdown, its deadline) decided
// nothing about it: the hold keeps its skip count, neither added to nor
// dropped.
func TestExpirerStopDuringAHoldKeepsItsCount(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	h, err := newTestService(t, tx).CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "fan"), EventID: f.eventID, TicketIDs: f.tickets})
	if err != nil {
		t.Fatal(err)
	}
	pastExpiry(t, tx, h.ID)
	e := mustExpirer(NewRepository(tx), nil)
	e.skips = map[int64]int{h.ID: 3}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	e.beforeExpire = func(id int64) {
		if id == h.ID {
			stop()
		}
	}
	if _, err := e.ExpireDue(runCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ExpireDue: %v; want stopped at the hold", err)
	}
	if e.skips[h.ID] != 3 {
		t.Errorf("after a run stopped at the hold: count %d; want 3, kept", e.skips[h.ID])
	}
}

// The lock timeout must be at least 1 ms: Postgres reads "0ms" as none,
// so a zero would make every hold wait forever. A run with one fails each
// hold, loudly, instead.
func TestLockTimeoutSetting(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{{500 * time.Millisecond, "500ms"}, {time.Millisecond, "1ms"}, {1500 * time.Microsecond, "1ms"}, {999 * time.Microsecond, ""}, {0, ""}, {-time.Second, ""}} {
		got, err := lockTimeoutSetting(tc.d)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("lockTimeoutSetting(%s) = %q, %v; want %q", tc.d, got, err, tc.want)
		}
	}
	e := &Expirer{lockTimeout: 0}
	if _, _, err := e.expire(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "at least 1ms") {
		t.Errorf("expire with a zero lock timeout: %v; want refused", err)
	}
}

// SET LOCAL lasts only for its transaction: after an expiry commits, and
// after one rolls back (a lock timeout), the connection's lock_timeout is
// back to the server's (0, none), so the pool's next user doesn't inherit
// it. One connection in the pool, so the check runs on the same one.
func TestExpiryLockTimeoutDoesNotLeak(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	holds := dueHolds(t, pool, f, 2)
	opts := database.DefaultOptions()
	opts.MaxConns, opts.MinConns = 1, 0
	one, err := database.NewPool(ctx, os.Getenv("DATABASE_URL"), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	var before string
	if err := one.QueryRow(ctx, `SHOW lock_timeout`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	e := mustExpirer(NewRepository(one), nil)
	e.lockTimeout = 200 * time.Millisecond
	check := func(after string) {
		t.Helper()
		var got string
		if err := one.QueryRow(ctx, `SHOW lock_timeout`).Scan(&got); err != nil || got != before {
			t.Errorf("lock_timeout after %s: %q, %v; want %q, as before", after, got, err, before)
		}
	}

	if _, expired, err := e.expire(ctx, holds[0]); err != nil || !expired {
		t.Fatalf("expire: %v, %v", expired, err)
	}
	check("a commit")

	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	exec(t, blocker, `SELECT 1 FROM tickets WHERE ticket_id = $1 FOR UPDATE`, f.tickets[1])
	if _, _, err := e.expire(ctx, holds[1]); !isLockTimeout(err) {
		t.Fatalf("expire with its ticket locked: %v; want the lock timeout", err)
	}
	check("a rollback")
}

// dueHolds makes n committed holds of the fixture, one ticket each (in
// order), past their expiry, oldest first.
func dueHolds(t *testing.T, pool *pgxpool.Pool, f fixture, n int) []int64 {
	t.Helper()
	s := newTestService(t, pool)
	var holds []int64
	for i := range n {
		h, err := s.CreateHold(context.Background(), CreateHoldInput{UserID: f.user(t, pool, "fan"+itoa(int64(i))), EventID: f.eventID, TicketIDs: f.tickets[i : i+1]})
		if err != nil {
			t.Fatal(err)
		}
		exec(t, pool, `UPDATE holds SET expires_at = now() - interval '1 minute' + $2 * interval '1 second' WHERE hold_id = $1`, h.ID, i)
		holds = append(holds, h.ID)
	}
	return holds
}

// A hold whose transaction fails (here: a statement timing out while one
// of its tickets is locked by another session) is counted and skipped: the other due holds are still expired,
// and the run ends with an error naming the failure, for the next run to
// try again. Its batch came back short, so the run listed every due hold:
// it is complete, and forgets the skip count of a hold no longer due (the
// third review of build step 7, 2026-12-10: the failure kept it).
func TestExpirerSkipsAFailingHold(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	holds := dueHolds(t, pool, f, 2)
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	exec(t, blocker, `SELECT 1 FROM tickets WHERE ticket_id = $1 FOR UPDATE`, f.tickets[0])

	tx := testTx(t)
	// The statement's own timeout (57014), shorter than the worker's lock
	// timeout (10 s here), which would only skip the hold. 2 s, as every
	// other statement of the run gets it too (200 ms timed out the other
	// hold's expiry on a machine running the whole suite: the flaky tests'
	// round, 2026-12-29).
	exec(t, tx, `SET LOCAL statement_timeout = '2s'`)
	e := mustExpirer(NewRepository(tx), nil)
	e.lockTimeout = 10 * time.Second
	e.skips = map[int64]int{-1: 3} // a hold skipped before, no longer due
	result, err := e.ExpireDue(ctx)
	if _, kept := e.skips[-1]; kept {
		t.Errorf("after a run that listed every due hold, one failing: %v; want the stale count forgotten", e.skips)
	}
	if err == nil || result.Failed < 1 || !strings.Contains(fmt.Sprint(err), fmt.Sprintf("expire hold %d", holds[0])) {
		t.Errorf("ExpireDue: %+v, %v; want an error naming hold %d", result, err, holds[0])
	}
	if st, _ := holdStatus(t, tx, holds[0]); st != statusActive {
		t.Errorf("the failing hold is %s; want still active", st)
	}
	if st, _ := holdStatus(t, tx, holds[1]); st != statusExpired {
		t.Errorf("the other due hold is %s; want expired despite the failure", st)
	}
}

// A run stopped (its deadline here) after a hold failed says so: how many
// expired and failed, and the first failure, with the stop as the error.
// Both holds' tickets are locked: the first fails at the statement
// timeout (2 s, under the run's 10 s lock timeout), the second is still
// waiting when the run's deadline passes, 1.5 s later (300 ms and 500 ms
// left too little for the listing on a machine running the whole suite:
// the flaky tests' round, 2026-12-29).
func TestExpirerStoppedErrorSaysWhatHappened(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	holds := dueHolds(t, pool, f, 2)
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	exec(t, blocker, `SELECT 1 FROM tickets WHERE ticket_id = ANY($1) FOR UPDATE`, f.tickets)

	tx := testTx(t)
	exec(t, tx, `SET LOCAL statement_timeout = '2s'`)
	runCtx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
	defer cancel()
	e := mustExpirer(NewRepository(tx), nil)
	e.lockTimeout = 10 * time.Second
	result, err := e.ExpireDue(runCtx)
	text := fmt.Sprint(err)
	if !errors.Is(err, context.DeadlineExceeded) || result.Failed != 1 ||
		!strings.Contains(text, "1 failed") || !strings.Contains(text, fmt.Sprintf("first failure: expire hold %d", holds[0])) {
		t.Errorf("ExpireDue: %+v, %v; want stopped by its deadline, naming 1 failed and hold %d", result, err, holds[0])
	}
}

// On shutdown (or the run's deadline) the run stops between holds, with
// the cancellation as its error, and expires nothing more.
func TestExpirerStopsWhenCancelled(t *testing.T) {
	tx := testTx(t)
	ctx := context.Background()
	f := newFixture(t, tx, 1)
	h, err := newTestService(t, tx).CreateHold(ctx, CreateHoldInput{UserID: f.user(t, tx, "fan"), EventID: f.eventID, TicketIDs: f.tickets})
	if err != nil {
		t.Fatal(err)
	}
	pastExpiry(t, tx, h.ID)
	gone, cancel := context.WithTimeout(ctx, -time.Second)
	defer cancel()
	result, err := mustExpirer(NewRepository(tx), nil).ExpireDue(gone)
	if !errors.Is(err, context.DeadlineExceeded) || result.Expired != 0 {
		t.Errorf("ExpireDue cancelled: %+v, %v; want stopped, nothing expired", result, err)
	}
	if st, _ := holdStatus(t, tx, h.ID); st != statusActive {
		t.Errorf("hold is %s; want still active", st)
	}
}

// The expiry wait's numbers are the decided ones (4.8): at least 1 s, at
// most 30 s.
func TestExpiryWaits(t *testing.T) {
	if ExpiryMinWait != time.Second || ExpiryMaxWait != 30*time.Second {
		t.Errorf("waits %s to %s; want 1s to 30s", ExpiryMinWait, ExpiryMaxWait)
	}
}

// End to end, committed, with the runner (4.8's tests): the job wakes at
// the next expiry, so a hold is freed about a second after it at most, by
// the second run (the first finds nothing due and sleeps until it); a
// worker that only checked every second would need four runs; and
// a hold created during a long sleep, expiring sooner than what the job
// waits for, is still freed, by the cap (MaxWait: 30 s in production, 3 s
// here). Like the real worker, the job expires any hold of the database
// that is due.
func TestExpiryJobWakesAtTheNextExpiry(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	s := newTestService(t, pool)
	e := mustExpirer(NewRepository(pool), nil)
	const maxWait = 3 * time.Second
	var runs atomic.Int32
	expiresIn := func(fan string, ticket int, d time.Duration) int64 {
		t.Helper()
		h, err := s.CreateHold(ctx, CreateHoldInput{UserID: f.user(t, pool, fan), EventID: f.eventID, TicketIDs: f.tickets[ticket : ticket+1]})
		if err != nil {
			t.Fatal(err)
		}
		exec(t, pool, `UPDATE holds SET expires_at = now() + $2::bigint * interval '1 millisecond' WHERE hold_id = $1`, h.ID, d.Milliseconds())
		return h.ID
	}
	// expiredWithin waits for the hold to be expired, and fails past limit.
	expiredWithin := func(name string, id int64, limit time.Duration) time.Duration {
		t.Helper()
		start := time.Now()
		for time.Since(start) < limit {
			if st, _ := holdStatus(t, pool, id); st == statusExpired {
				return time.Since(start)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: not expired within %s", name, limit)
		return 0
	}

	first := expiresIn("first", 0, 2500*time.Millisecond)
	jobCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs.RunScheduled(jobCtx, "test-hold-expiry", jobs.Schedule{MinWait: ExpiryMinWait, MaxWait: maxWait, Timeout: 10 * time.Second},
			func(ctx context.Context) (time.Duration, error) {
				runs.Add(1)
				if _, err := e.ExpireDue(ctx); err != nil {
					return maxWait, err
				}
				wait, ok, err := e.NextExpiry(ctx)
				if !ok {
					wait = time.Hour // nothing active: the cap
				}
				return wait, err
			})
	}()
	defer func() { stop(); <-done }()

	if took := expiredWithin("a hold due in 2.5 s", first, 2500*time.Millisecond+ExpiryMinWait+time.Second); took < 2400*time.Millisecond {
		t.Errorf("expired after %s; want not before its expiry (2.5 s)", took)
	}
	if n := runs.Load(); n > 2 {
		t.Errorf("%d runs until the hold was freed; want 2 (wake at its expiry, not every second)", n)
	}
	// The job now sleeps up to the cap; this hold, due in half a second,
	// was created during that sleep.
	time.Sleep(200 * time.Millisecond)
	second := expiresIn("second", 1, 500*time.Millisecond)
	expiredWithin("a hold created during the sleep", second, maxWait+time.Second)
}

// Ending or shrinking a hold never touches a ticket already sold (open-items,
// before step 5), through every path that frees tickets: DELETE, the
// expiry worker, a POST expiring the fan's stale hold, and a PATCH removing
// another seat. The sold ticket still points at the hold, the worst case
// (the payment webhook's conversion is built in step 5); it keeps its
// status, owner and ticket code, and the held ones are freed.
func TestFreeingAHoldNeverTouchesASoldTicket(t *testing.T) {
	for _, path := range []string{"DELETE", "the expiry worker", "a POST expiring the stale hold", "a PATCH removing a seat"} {
		t.Run(path, func(t *testing.T) {
			tx := testTx(t)
			ctx := context.Background()
			f := newFixture(t, tx, 4)
			s := newTestService(t, tx)
			fan := f.user(t, tx, "fan")
			h, err := s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[:3]})
			if err != nil {
				t.Fatal(err)
			}
			sold := f.tickets[0]
			exec(t, tx, `UPDATE tickets SET ticket_status = 'sold', owner_id = $2, barcode = 'CODE-' || $1::text WHERE ticket_id = $1`, sold, fan)

			switch path {
			case "DELETE":
				err = s.ReleaseHold(ctx, fan, h.ID)
			case "the expiry worker":
				pastExpiry(t, tx, h.ID)
				_, err = mustExpirer(NewRepository(tx), nil).ExpireDue(ctx)
			case "a POST expiring the stale hold":
				pastExpiry(t, tx, h.ID)
				_, err = s.CreateHold(ctx, CreateHoldInput{UserID: fan, EventID: f.eventID, TicketIDs: f.tickets[3:]})
			case "a PATCH removing a seat":
				// It names the sold ticket too: no longer in the hold, so
				// refused (400 tickets_not_in_hold), and nothing changes.
				_, err = s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: h.ID, Remove: []int64{sold, f.tickets[1]}})
				wantCode(t, err, "tickets_not_in_hold")
				_, err = s.UpdateHold(ctx, UpdateHoldInput{UserID: fan, HoldID: h.ID, Remove: f.tickets[1:2]})
			}
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}

			var status string
			var owner *int64
			var code *string
			if err := tx.QueryRow(ctx, `SELECT ticket_status, owner_id, barcode FROM tickets WHERE ticket_id = $1`, sold).Scan(&status, &owner, &code); err != nil {
				t.Fatal(err)
			}
			if status != "sold" || owner == nil || *owner != fan || code == nil || *code != "CODE-"+itoa(sold) {
				t.Errorf("the sold ticket after %s: %s, owner %v, code %v; want sold to the fan, untouched", path, status, owner, code)
			}
			if st, _ := ticketState(t, tx, f.tickets[1]); st != "available" {
				t.Errorf("a held ticket after %s: %s; want available", path, st)
			}
		})
	}
}
