package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// The session cleanup against the real Postgres, each test in a rolled-back
// transaction (skipped without DATABASE_URL). The cleanup locks every row it
// deletes until the transaction ends, so the tests touch only their own
// rows (found in review, 2026-12-01): their sessions expire in 1990, and the
// cutoff is just after, before any other test's sessions (internal/db's
// start in 2000). A cutoff of "now" would also lock committed rows of a
// test running at the same time in another package, which could then hang
// on them.

// cutoff1990 is the scoped tests' "now": after their sessions' expiries,
// before every other test's.
var cutoff1990 = time.Date(1990, 1, 1, 12, 0, 0, 0, time.UTC)

// insertSession stores a session for userID expiring at expiresAt, and
// returns its token hash.
func insertSession(t *testing.T, st serviceTest, userID int64, expiresAt time.Time) []byte {
	t.Helper()
	hash := make([]byte, 32)
	_, _ = rand.Read(hash)
	created := expiresAt.Add(-time.Hour)
	if _, err := st.tx.Exec(ctx,
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, absolute_expires_at) VALUES ($1, $2, $3, $4, $4)`,
		hash, userID, created, expiresAt); err != nil {
		t.Fatal(err)
	}
	return hash
}

// sessionExists reports whether the session with hash is still stored.
func sessionExists(t *testing.T, st serviceTest, hash []byte) bool {
	t.Helper()
	var n int
	if err := st.tx.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE token_hash = $1`, hash).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// Expired sessions are deleted as soon as they have expired (decided
// 2026-11-30, option 3A), in batches until one deletes none; valid
// ones are kept, and so is one expiring during the run (it waits for the
// next run).
func TestSessionCleanerDeletesOnlyExpiredSessions(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("cleanup"))
	now := cutoff1990

	var expired [][]byte
	for i := range 5 {
		expired = append(expired, insertSession(t, st, fan.User.ID, now.Add(-time.Duration(i+1)*time.Minute)))
	}
	atTheEdge := insertSession(t, st, fan.User.ID, now) // expires_at = now: expired (the query's <=)
	later := insertSession(t, st, fan.User.ID, now.Add(time.Second))
	valid := insertSession(t, st, fan.User.ID, now.Add(24*time.Hour))

	cleaner := NewSessionCleaner(st.repo, func() time.Time { return now })
	cleaner.batchSize = 2
	result, err := cleaner.DeleteExpired(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i, hash := range append(expired, atTheEdge) {
		if sessionExists(t, st, hash) {
			t.Errorf("expired session %d is still stored", i+1)
		}
	}
	for name, hash := range map[string][]byte{"the one expiring during the run": later, "the valid one": valid, "the signup's": hashToken(fan.Token)} {
		if !sessionExists(t, st, hash) {
			t.Errorf("%s was deleted", name)
		}
	}
	// 6 sessions in batches of 2, and the run ends on a batch deleting none.
	if result != (CleanupResult{Deleted: 6, Batches: 4}) {
		t.Errorf("result %+v, want 6 deleted in 4 batches", result)
	}
}

// The organizer sessions' cleaner has the same rules (step 6): expired
// ones go, in batches until one deletes none; valid ones and one expiring
// during the run stay. Fan sessions are left alone.
func TestOrgSessionCleanerDeletesOnlyExpiredSessions(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("org-cleanup"))
	orgID, err := st.queries.CreateOrganization(ctx, uniqueEmail("org-cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.queries.AddMember(ctx, db.AddMemberParams{OrgID: orgID, UserID: fan.User.ID, MemberRole: RoleOwner}); err != nil {
		t.Fatal(err)
	}
	now := cutoff1990
	insert := func(expiresAt time.Time) []byte {
		t.Helper()
		hash := make([]byte, 32)
		_, _ = rand.Read(hash)
		if _, err := st.tx.Exec(ctx, `INSERT INTO org_sessions (token_hash, user_id, org_id, created_at, expires_at, absolute_expires_at)
			VALUES ($1, $2, $3, $4, $5, $5)`, hash, fan.User.ID, orgID, expiresAt.Add(-time.Hour), expiresAt); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	exists := func(hash []byte) bool {
		t.Helper()
		var n int
		if err := st.tx.QueryRow(ctx, `SELECT count(*) FROM org_sessions WHERE token_hash = $1`, hash).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	var expired [][]byte
	for i := range 5 {
		expired = append(expired, insert(now.Add(-time.Duration(i+1)*time.Minute)))
	}
	atTheEdge := insert(now)
	later := insert(now.Add(time.Second))
	valid := insert(now.Add(24 * time.Hour))
	fanExpired := insertSession(t, st, fan.User.ID, now.Add(-time.Minute))

	cleaner := NewOrgSessionCleaner(st.repo, func() time.Time { return now })
	cleaner.batchSize = 2
	result, err := cleaner.DeleteExpired(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i, hash := range append(expired, atTheEdge) {
		if exists(hash) {
			t.Errorf("expired organizer session %d is still stored", i+1)
		}
	}
	for name, hash := range map[string][]byte{"the one expiring during the run": later, "the valid one": valid} {
		if !exists(hash) {
			t.Errorf("%s was deleted", name)
		}
	}
	if !sessionExists(t, st, fanExpired) {
		t.Error("the organizer cleaner deleted a fan session")
	}
	if result != (CleanupResult{Deleted: 6, Batches: 4}) {
		t.Errorf("result %+v, want 6 deleted in 4 batches", result)
	}
}

// A run with nothing expired is one short batch.
func TestSessionCleanerWithNothingToDelete(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("cleanup-none"))
	// Long ago: nothing, not even other tests' sessions, had expired then.
	cleaner := NewSessionCleaner(st.repo, func() time.Time { return time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC) })
	result, err := cleaner.DeleteExpired(ctx)
	if err != nil || result != (CleanupResult{Deleted: 0, Batches: 1}) {
		t.Errorf("DeleteExpired = %+v, %v; want nothing deleted in 1 batch", result, err)
	}
	if !sessionExists(t, st, hashToken(fan.Token)) {
		t.Error("the fan's session was deleted")
	}
}

// A cancelled run (the worker's shutdown, or the run's deadline) stops
// before the next batch; its error says how many it had deleted, so the
// job's log line shows it.
func TestSessionCleanerStopsWhenCancelled(t *testing.T) {
	st := newServiceTest(t)
	fan := st.signup(t, uniqueEmail("cleanup-cancel"))
	hash := insertSession(t, st, fan.User.ID, cutoff1990.Add(-time.Minute))

	c, cancel := context.WithCancel(ctx)
	cancel()
	cleaner := NewSessionCleaner(st.repo, func() time.Time { return cutoff1990 })
	result, err := cleaner.DeleteExpired(c)
	if !errors.Is(err, context.Canceled) || result != (CleanupResult{}) {
		t.Fatalf("DeleteExpired = %+v, %v; want context.Canceled before any batch", result, err)
	}
	if err.Error() != "session cleanup (stopped after deleting 0): context canceled" {
		t.Errorf("error %q, want the count deleted so far", err)
	}
	if !sessionExists(t, st, hash) {
		t.Error("a cancelled run deleted a session")
	}
}

// A database error ends the run with what was deleted so far, in the
// result and in the error.
func TestSessionCleanerReportsAFailure(t *testing.T) {
	st := newServiceTest(t)
	hook := &hookConn{Conn: st.tx, failExec: "DeleteExpiredSessions"}
	cleaner := NewSessionCleaner(NewRepository(hook), time.Now)
	_, err := cleaner.DeleteExpired(ctx)
	if !errors.Is(err, errHook) {
		t.Fatalf("err = %v, want the database error", err)
	}
	if want := "session cleanup (failed after deleting 0): delete expired sessions: " + errHook.Error(); err.Error() != want {
		t.Errorf("error %q, want %q", err, want)
	}
}

// scriptedCleaner is a cleaner whose batches return the given counts in
// order (then 0), recording the cutoff each batch was given.
func scriptedCleaner(now func() time.Time, counts ...int64) (*SessionCleaner, *[]time.Time) {
	var cutoffs []time.Time
	c := &SessionCleaner{now: now, batchSize: 2}
	c.deleteBatch = func(_ context.Context, cutoff time.Time, _ int32) (int64, error) {
		cutoffs = append(cutoffs, cutoff)
		if len(counts) == 0 {
			return 0, nil
		}
		n := counts[0]
		counts = counts[1:]
		return n, nil
	}
	return c, &cutoffs
}

// A short batch doesn't end the run (found in review, 2026-11-30): rows a
// sliding session held locked were skipped, and a backlog may be behind
// them. Only a batch deleting none does.
func TestSessionCleanerGoesOnAfterAShortBatch(t *testing.T) {
	c, _ := scriptedCleaner(time.Now, 2, 1, 2, 1)
	result, err := c.DeleteExpired(ctx)
	if err != nil || result != (CleanupResult{Deleted: 6, Batches: 5}) {
		t.Errorf("DeleteExpired = %+v, %v; want 6 deleted in 5 batches (the last one empty)", result, err)
	}
}

// The cutoff is read once per run: a clock moving during the run doesn't
// change what gets deleted, and the run still ends.
func TestSessionCleanerReadsTheCutoffOnce(t *testing.T) {
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	clock := start
	c, cutoffs := scriptedCleaner(func() time.Time {
		now := clock
		clock = clock.Add(time.Hour) // a clock racing ahead between reads
		return now
	}, 2, 2, 2)
	if _, err := c.DeleteExpired(ctx); err != nil {
		t.Fatal(err)
	}
	if len(*cutoffs) != 4 {
		t.Fatalf("%d batches, want 4", len(*cutoffs))
	}
	for i, cutoff := range *cutoffs {
		if !cutoff.Equal(start) {
			t.Errorf("batch %d: cutoff %s, want the run's start %s", i+1, cutoff, start)
		}
	}
}

// A batch cut off because the run's context ended (its deadline, or the
// shutdown) is reported as stopped, not failed: the database didn't fail.
func TestSessionCleanerCutOffMidBatchSaysStopped(t *testing.T) {
	c, cancel := context.WithCancel(ctx)
	cleaner, _ := scriptedCleaner(time.Now, 2)
	batches := 0
	inner := cleaner.deleteBatch
	cleaner.deleteBatch = func(ctx context.Context, cutoff time.Time, size int32) (int64, error) {
		if batches++; batches == 2 {
			cancel() // the run ends during this batch
			return 0, fmt.Errorf("delete expired sessions: %w", context.Canceled)
		}
		return inner(ctx, cutoff, size)
	}
	result, err := cleaner.DeleteExpired(c)
	if want := "session cleanup (stopped after deleting 2): delete expired sessions: context canceled"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
	if result.Deleted != 2 {
		t.Errorf("result %+v, want the 2 deleted before", result)
	}
}

// A real database failure right before the run ends still says "failed"
// (found in review, 2026-12-01): only the cancellation itself is a stop.
func TestSessionCleanerFailureNearTheDeadlineSaysFailed(t *testing.T) {
	c, cancel := context.WithCancel(ctx)
	cleaner, _ := scriptedCleaner(time.Now)
	cleaner.deleteBatch = func(context.Context, time.Time, int32) (int64, error) {
		cancel() // the run's context ends too, just after the failure
		return 0, errors.New("delete expired sessions: connection reset by peer")
	}
	_, err := cleaner.DeleteExpired(c)
	if want := "session cleanup (failed after deleting 0): delete expired sessions: connection reset by peer"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}
