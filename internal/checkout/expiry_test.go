package checkout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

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
	e := NewExpirer(NewRepository(tx), seats)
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
	e := NewExpirer(NewRepository(tx), seats)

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
// skipped, never waited for (SKIP LOCKED, decided 2026-12-08): the other
// due holds are expired at once, the run ends without an error, and the
// next run, once the lock is gone, expires it. No lock_timeout: waiting
// would hang until the test's own deadline. Batches of 1: the locked hold,
// the oldest, isn't listed again in the run (it would come back first
// forever).
func TestExpirerSkipsALockedHold(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	f := committedFixture(t, pool, 2)
	holds := dueHolds(t, pool, f, 2)
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	exec(t, blocker, `SELECT 1 FROM holds WHERE hold_id = $1 FOR UPDATE`, holds[0])

	tx := testTx(t) // the expiry rolls back with it; the fixture's cleanup runs after
	e := NewExpirer(NewRepository(tx), nil)
	e.batchSize = 1
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start := time.Now()
	result, err := e.ExpireDue(runCtx)
	if took := time.Since(start); err != nil || result.Failed != 0 || took > 3*time.Second {
		t.Fatalf("ExpireDue with a locked hold: %+v, %v, after %s; want no error, no waiting", result, err, took)
	}
	if st, _ := holdStatus(t, tx, holds[0]); st != statusActive {
		t.Errorf("the locked hold is %s; want still active", st)
	}
	if st, _ := holdStatus(t, tx, holds[1]); st != statusExpired {
		t.Errorf("the other due hold is %s; want expired", st)
	}

	_ = blocker.Rollback(ctx)
	if _, err := e.ExpireDue(runCtx); err != nil {
		t.Fatal(err)
	}
	if st, _ := holdStatus(t, tx, holds[0]); st != statusExpired {
		t.Errorf("the hold once unlocked is %s; want expired by the next run", st)
	}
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

// A hold whose transaction fails (here: one of its tickets locked by
// another session past the lock timeout; only the hold row is skipped when
// locked) is counted and skipped: the other due holds are still expired,
// and the run ends with an error naming the failure, for the next run to
// try again.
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
	exec(t, tx, `SET LOCAL lock_timeout = '200ms'`)
	result, err := NewExpirer(NewRepository(tx), nil).ExpireDue(ctx)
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
// Both holds' tickets are locked: the first fails at the lock timeout, the
// second is still waiting when the run's deadline passes.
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
	exec(t, tx, `SET LOCAL lock_timeout = '300ms'`)
	runCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	result, err := NewExpirer(NewRepository(tx), nil).ExpireDue(runCtx)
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
	result, err := NewExpirer(NewRepository(tx), nil).ExpireDue(gone)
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
	e := NewExpirer(NewRepository(pool), nil)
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
